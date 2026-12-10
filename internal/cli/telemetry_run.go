package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/meetstream-ai/cli/internal/api"
	"github.com/meetstream-ai/cli/internal/telemetry"
)

// traceID is a random id for this process run, so its events can be grouped.
var traceID = newTraceID()

func newTraceID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// loginHint is the hint every "not signed in / key rejected" error carries.
const loginHint = "run: meetstream login"

// trackRun sends cli_command_run for a finished command and returns the wait.
// Anonymous: the command, version and result class only. Never the error
// message, flags, ids, URLs or any other content.
func trackRun(cmd *cobra.Command, info BuildInfo, err error, code int, took time.Duration) (wait func()) {
	name, path := "unknown", "unknown"
	if cmd != nil && (commandStarted || cmd.HasParent()) {
		name = cmd.Name()
		path = strings.TrimSpace(strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name()))
		if path == "" {
			path = "home"
		}
	}
	errType, status := errorType(err, code)
	props := map[string]any{
		"command": name, "command_path": path, "version": info.Version,
		"duration_ms": took.Milliseconds(), "ok": err == nil, "exit_code": code,
		"error_type": errType, "trace_id": traceID, "dev_build": devBuild(info.Version),
	}
	if status != 0 {
		props["http_status"] = status
	}
	return telemetry.Track("cli_command_run", props, 800*time.Millisecond)
}

// devBuild is true for builds without a release version (go build, go run).
func devBuild(v string) bool {
	return v == "" || v == "0.0.0" || strings.Contains(v, "dev")
}

// errorType classifies a failure for telemetry. The status is the HTTP status
// when the failure came from an API answer, else 0.
func errorType(err error, code int) (string, int) {
	if err == nil {
		return "", 0
	}
	status := 0
	var ee *ExitError
	if errors.As(err, &ee) {
		status = ee.status
	}
	var ae *api.Error
	var nr *api.NotReadyError
	if status == 0 && errors.As(err, &ae) {
		status = ae.Status
	} else if status == 0 && errors.As(err, &nr) {
		status = 202
	}
	// Only errors from a network call count as network/timeout: a failed write
	// to stdout also has Timeout(), but it is not a network failure.
	var ue *url.Error
	var oe *net.OpError
	var de *net.DNSError
	var ne net.Error
	isNet := errors.As(err, &ue) || errors.As(err, &oe) || errors.As(err, &de)
	switch {
	case code == 130 || errors.Is(err, context.Canceled):
		return "cancelled", status
	case status != 0:
		return statusType(status), status
	case errors.Is(err, context.DeadlineExceeded) || (isNet && errors.As(err, &ne) && ne.Timeout()):
		return "timeout", 0
	case ee != nil && ee.Hint == loginHint:
		return "auth", 0
	case code == 2:
		return "usage", 0
	case isNet:
		return "network", 0
	}
	return "unknown", 0
}

// statusTypes maps an HTTP status to an error class.
var statusTypes = map[int]string{
	400: "validation", 409: "validation", 422: "validation",
	401: "auth", 403: "auth",
	404: "not_found", 410: "not_found",
	408: "timeout", 429: "rate_limited",
}

func statusType(status int) string {
	if t, ok := statusTypes[status]; ok {
		return t
	}
	if status >= 500 {
		return "server"
	}
	return "unknown"
}
