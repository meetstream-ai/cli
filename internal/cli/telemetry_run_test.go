package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/meetstream-ai/cli/internal/api"
	"github.com/meetstream-ai/cli/internal/config"
	"github.com/meetstream-ai/cli/internal/telemetry"
)

// runTracked runs the CLI through execute (as main does) with telemetry on and
// returns the exit code and the raw cli_command_run body PostHog received.
func runTracked(t *testing.T, env map[string]string, args ...string) (int, string) {
	t.Helper()
	t.Setenv("MEETSTREAM_TELEMETRY_TEST", "1")
	t.Setenv("MEETSTREAM_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("MEETSTREAM_CONFIG_DIR", t.TempDir())
	t.Setenv("MEETSTREAM_API_KEY", "")
	isolateAgentLookup(t)
	for k, v := range env {
		t.Setenv(k, v)
	}
	got := make(chan string, 4)
	ph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer ph.Close()
	old := telemetry.Endpoint
	telemetry.Endpoint = ph.URL
	defer func() { telemetry.Endpoint = old }()

	g = globals{}
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	stdout := os.Stdout
	os.Stdout = devnull
	root := NewRoot(BuildInfo{Version: "1.2.3", Commit: "abc", Date: "today"})
	root.SetArgs(args)
	code := execute(root, BuildInfo{Version: "1.2.3", Commit: "abc", Date: "today"})
	os.Stdout = stdout
	_ = devnull.Close()
	select {
	case b := <-got:
		if len(got) != 0 {
			t.Fatalf("more than one event sent")
		}
		return code, b
	default:
		return code, ""
	}
}

func props(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	if m["event"] != "cli_command_run" {
		t.Fatalf("event %v", m["event"])
	}
	return m["properties"].(map[string]any)
}

var allowedProps = map[string]bool{
	"$lib": true, "os": true, "arch": true, "command": true, "command_path": true, "version": true,
	"duration_ms": true, "ok": true, "exit_code": true, "error_type": true, "http_status": true,
	"trace_id": true, "dev_build": true, "account_id": true,
}

func checkAllowed(t *testing.T, p map[string]any) {
	t.Helper()
	for k := range p {
		if !allowedProps[k] {
			t.Errorf("unexpected property %q", k)
		}
	}
	if id, _ := p["trace_id"].(string); !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Errorf("trace_id %q", id)
	}
	if _, ok := p["duration_ms"].(float64); !ok {
		t.Errorf("duration_ms %v", p["duration_ms"])
	}
	if p["dev_build"] != false {
		t.Errorf("dev_build %v for 1.2.3", p["dev_build"])
	}
}

func TestTelemetryOnSuccess(t *testing.T) {
	code, body := runTracked(t, nil, "version", "--json")
	if code != 0 || body == "" {
		t.Fatalf("code=%d body=%q", code, body)
	}
	p := props(t, body)
	checkAllowed(t, p)
	if p["ok"] != true || p["exit_code"] != float64(0) || p["error_type"] != "" || p["command_path"] != "version" {
		t.Fatalf("properties %v", p)
	}
	if _, ok := p["http_status"]; ok {
		t.Fatalf("http_status on success: %v", p)
	}
}

func TestTelemetryOnFailure(t *testing.T) {
	key := "ms_live_supersecret_9876"
	botID := "bot-0f3c-private-id"
	apiMsg := "bot belongs to another workspace: acme-secret"
	for _, tc := range []struct {
		name   string
		status int
		want   string
		exit   int
	}{
		{"not found", 404, "not_found", 1},
		{"server", 503, "server", 1},
		{"rejected key", 401, "auth", 2},
		{"rate limited", 429, "rate_limited", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"detail":%q}`, apiMsg)
			}))
			defer srv.Close()
			code, body := runTracked(t, map[string]string{"MEETSTREAM_API_KEY": key, "MEETSTREAM_API_URL": srv.URL}, "bots", "status", botID, "--json")
			if code != tc.exit || body == "" {
				t.Fatalf("code=%d body=%q", code, body)
			}
			p := props(t, body)
			checkAllowed(t, p)
			if p["ok"] != false || p["exit_code"] != float64(tc.exit) || p["error_type"] != tc.want || p["http_status"] != float64(tc.status) || p["command_path"] != "bots status" {
				t.Fatalf("properties %v", p)
			}
			for _, bad := range []string{key, "supersecret", botID, apiMsg, "acme", srv.URL, "127.0.0.1", "/bots"} {
				if strings.Contains(body, bad) {
					t.Fatalf("event carries %q: %s", bad, body)
				}
			}
		})
	}
}

func TestTelemetryUsageAndAuthFailures(t *testing.T) {
	code, body := runTracked(t, nil, "auth", "status", "--json", "--no-input")
	p := props(t, body)
	checkAllowed(t, p)
	if code != 2 || p["ok"] != false || p["exit_code"] != float64(2) || p["error_type"] != "auth" {
		t.Fatalf("code=%d properties %v", code, p)
	}
	if _, ok := p["http_status"]; ok {
		t.Fatalf("http_status without an API answer: %v", p)
	}

	// A rejected command line: the event says usage and never echoes the typo.
	code, body = runTracked(t, nil, "bots", "status", "--secret-flag=hunter2", "x")
	p = props(t, body)
	if code != 2 || p["error_type"] != "usage" || p["command_path"] != "bots status" || strings.Contains(body, "hunter2") || strings.Contains(body, "secret-flag") {
		t.Fatalf("code=%d body %s", code, body)
	}
	code, body = runTracked(t, nil, "no-such-command-xyz")
	p = props(t, body)
	if code != 2 || p["error_type"] != "usage" || p["command"] != "unknown" || strings.Contains(body, "no-such-command") {
		t.Fatalf("code=%d body %s", code, body)
	}
}

func TestTelemetryHelpSendsNothing(t *testing.T) {
	if code, body := runTracked(t, nil, "--help"); code != 0 || body != "" {
		t.Fatalf("code=%d body=%q", code, body)
	}
}

func TestTelemetryOffSendsNothing(t *testing.T) {
	if code, body := runTracked(t, map[string]string{"MEETSTREAM_TELEMETRY": "0"}, "version", "--json"); code != 0 || body != "" {
		t.Fatalf("code=%d body=%q", code, body)
	}
}

func TestErrorType(t *testing.T) {
	dnsErr := &net.DNSError{Err: "no such host", Name: "api.example", IsNotFound: true}
	for _, tc := range []struct {
		err    error
		code   int
		want   string
		status int
	}{
		{nil, 0, "", 0},
		{usageErr("bad flag", ""), 2, "usage", 0},
		{&ExitError{Code: 2, Message: "not signed in", Hint: loginHint}, 2, "auth", 0},
		{&ExitError{Code: 130, Message: "interrupted", Silent: true}, 130, "cancelled", 0},
		{context.Canceled, 1, "cancelled", 0},
		{fmt.Errorf("wait: %w", context.DeadlineExceeded), 1, "timeout", 0},
		{dnsErr, 1, "network", 0},
		{&url.Error{Op: "Get", URL: "http://x", Err: timeoutErr{}}, 1, "timeout", 0},
		{&url.Error{Op: "Get", URL: "http://x", Err: errors.New("connection refused")}, 1, "network", 0},
		{&os.PathError{Op: "write", Path: "/dev/stdout", Err: errors.New("closed")}, 1, "unknown", 0},
		{apiError(&api.Error{Status: 400, Body: "x"}), 1, "validation", 400},
		{apiError(&api.Error{Status: 422, Body: "x"}), 1, "validation", 422},
		{apiError(&api.Error{Status: 403, Body: "x"}), 2, "auth", 403},
		{apiError(&api.Error{Status: 500, Body: "x"}), 1, "server", 500},
		{&api.Error{Status: 404}, 1, "not_found", 404},
		{errors.New("something else"), 1, "unknown", 0},
	} {
		got, status := errorType(tc.err, tc.code)
		if got != tc.want || status != tc.status {
			t.Errorf("%v: got %q/%d, want %q/%d", tc.err, got, status, tc.want, tc.status)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestDevBuild(t *testing.T) {
	for v, want := range map[string]bool{"0.0.0-dev": true, "": true, "0.0.0": true, "1.4.0-dev.3": true, "1.4.0": false, "2.0.0-rc.1": false} {
		if devBuild(v) != want {
			t.Errorf("devBuild(%q) != %v", v, want)
		}
	}
}

// accountEvents runs trackRun against a local PostHog stand-in and returns the
// decoded events it received.
func accountEvents(t *testing.T, setup func(), runs int) []map[string]any {
	t.Helper()
	t.Setenv("MEETSTREAM_TELEMETRY_TEST", "1")
	t.Setenv("MEETSTREAM_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("MEETSTREAM_CONFIG_DIR", t.TempDir())
	t.Setenv("MEETSTREAM_API_KEY", "")
	got := make(chan string, 16)
	ph := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	defer ph.Close()
	old := telemetry.Endpoint
	telemetry.Endpoint = ph.URL
	defer func() { telemetry.Endpoint = old }()
	setup()
	for i := 0; i < runs; i++ {
		trackRun(nil, BuildInfo{Version: "1.2.3"}, nil, 0, time.Millisecond)()
	}
	close(got)
	var out []map[string]any
	for b := range got {
		if strings.Contains(b, "ms_test_key_1234") || strings.Contains(b, "ms_env_key_9999") {
			t.Fatalf("an API key was sent: %s", b)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(b), &m); err != nil {
			t.Fatalf("body %q: %v", b, err)
		}
		out = append(out, m)
	}
	return out
}

func saveLogin(t *testing.T, key, account string) {
	t.Helper()
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	c.APIKey, c.AccountID = key, account
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
}

func TestTelemetryLinksTheAccountOnce(t *testing.T) {
	const acct = "acct_0123456789abcdef"
	evs := accountEvents(t, func() { saveLogin(t, "ms_test_key_1234", acct) }, 2)
	var runs, links []map[string]any
	for _, e := range evs {
		if e["event"] == "$identify" {
			links = append(links, e)
		} else {
			runs = append(runs, e)
		}
	}
	if len(runs) != 2 || len(links) != 1 {
		t.Fatalf("want 2 runs and 1 link, got %d and %d: %v", len(runs), len(links), evs)
	}
	if links[0]["distinct_id"] != acct || links[0]["properties"].(map[string]any)["$anon_distinct_id"] != telemetry.AnonID() {
		t.Fatalf("link event: %v", links[0])
	}
	for _, r := range runs {
		p := r["properties"].(map[string]any)
		if p["account_id"] != acct || r["distinct_id"] != telemetry.AnonID() {
			t.Fatalf("run event: %v", r)
		}
		checkAllowed(t, p)
	}
}

func TestTelemetryHasNoAccountWithoutABrowserSignIn(t *testing.T) {
	for name, setup := range map[string]func(){
		"no key":            func() {},
		"pasted key":        func() { saveLogin(t, "ms_test_key_1234", "") },
		"malformed account": func() { saveLogin(t, "ms_test_key_1234", "someone@example.com") },
		"key from the environment": func() {
			saveLogin(t, "ms_test_key_1234", "acct_0123456789abcdef")
			t.Setenv("MEETSTREAM_API_KEY", "ms_env_key_9999")
		},
	} {
		evs := accountEvents(t, setup, 1)
		if len(evs) != 1 || evs[0]["event"] != "cli_command_run" {
			t.Fatalf("%s: want one run event, got %v", name, evs)
		}
		if _, has := evs[0]["properties"].(map[string]any)["account_id"]; has {
			t.Fatalf("%s: account_id sent: %v", name, evs[0])
		}
	}
}

func TestTelemetryOffLeavesTheConfigAlone(t *testing.T) {
	evs := accountEvents(t, func() {
		saveLogin(t, "ms_test_key_1234", "acct_0123456789abcdef")
		t.Setenv("MEETSTREAM_TELEMETRY", "0")
	}, 1)
	if len(evs) != 0 {
		t.Fatalf("events sent with telemetry off: %v", evs)
	}
	if raw, _ := os.ReadFile(config.Path()); strings.Contains(string(raw), "telemetry_identified") {
		t.Fatal("the config was changed with telemetry off")
	}
}
