// Package cli is the meetstream command tree.
//
// Conventions on every command (CLI-Anything):
//   - --json      machine output on stdout; human text goes to stderr
//   - --no-input  never prompt; fail with exit 2 and a hint instead
//   - exit codes  0 ok, 1 runtime/API error, 2 usage or missing auth,
//     3 not ready / not available, 4 transcript failed, 130 interrupted
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/meetstream-ai/cli/internal/ui"
)

type BuildInfo struct{ Version, Commit, Date string }

// Global flags, shared by every command.
type globals struct {
	JSON    bool
	NoInput bool
	NoColor bool
}

var g globals

// ExitError carries an exit code and an optional hint for the user.
type ExitError struct {
	Code    int
	Message string
	Hint    string
	Silent  bool // The command already emitted its result; do not print a second error.
	status  int  // HTTP status when the error came from an API answer (telemetry only).
}

func (e *ExitError) Error() string { return e.Message }

func usageErr(msg, hint string) error { return &ExitError{Code: 2, Message: msg, Hint: hint} }

// emit prints v as JSON on stdout when --json is set, else calls human().
func emit(v any, human func()) error {
	if g.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	human()
	return nil
}

func NewRoot(info BuildInfo) *cobra.Command {
	root := &cobra.Command{
		Use:   "meetstream",
		Short: "MeetStream from your terminal: meeting bots, transcripts and your own agent in the call",
		Long: ui.TitleStyle.Render("◆ MeetStream") + " " + ui.DimStyle.Render("v"+info.Version) + `
Send bots to Zoom, Google Meet and Microsoft Teams, read transcripts,
and bring your own agent CLI into the meeting.

Docs: https://docs.meetstream.ai   Keys: https://app.meetstream.ai/api-keys`,
		Version:       info.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			ui.Setup(g.NoColor, g.JSON)
			ui.Out = os.Stderr
			// The usage event goes out when the command ends (Execute), so it carries the result.
			commandStarted = true
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if g.JSON || g.NoInput || !ui.Interactive() {
				return cmd.Help()
			}
			return runHome(cmd, info)
		},
	}
	root.SetVersionTemplate("meetstream {{.Version}}\n")
	pf := root.PersistentFlags()
	pf.BoolVar(&g.JSON, "json", false, "machine-readable JSON on stdout")
	pf.BoolVar(&g.NoInput, "no-input", false, "never prompt; fail instead (for scripts and agents)")
	pf.BoolVar(&g.NoColor, "no-color", false, "plain output without colour (also NO_COLOR=1)")

	root.AddGroup(
		&cobra.Group{ID: "start", Title: "Get started:"},
		&cobra.Group{ID: "meet", Title: "Meetings:"},
		&cobra.Group{ID: "agent", Title: "Your agent in the call:"},
		&cobra.Group{ID: "tool", Title: "Tools:"},
	)

	root.AddCommand(
		newLoginCmd(info), newAuthCmd(info), newInitCmd(), newEnvCmd(),
		newJoinCmd(), newTranscriptionCmd(), newBotsCmd(), newLegacyBotCmd(), newTranscriptionsCmd(), newTranscribeCmd(), newTranscriptCmd(), newRecordingsCmd(), newBalanceCmd(), newMiaCmd(),
		newAgentCmd(info), newSetupShortcut(info), newBridgeCmd(info),
		newLoginsCmd(), newCalendarCmd(), newListenCmd(), newTriggerCmd(), newMockCmd(), newMCPCmd(), newAICmd(), newCommandsCmd(), newAPICmd(),
		newDoctorCmd(info), newDocsCmd(), newSkillCmd(), newVersionCmd(info),
	)
	root.SetHelpCommandGroupID("tool")
	root.SetCompletionCommandGroupID("tool")
	return root
}

// commandStarted is set once cobra has parsed the command line and is about to
// run a command (help and --version never get here).
var commandStarted bool

// Execute runs the CLI and returns the process exit code.
func Execute(info BuildInfo) int {
	return execute(NewRoot(info), info)
}

func execute(root *cobra.Command, info BuildInfo) int {
	start := time.Now()
	commandStarted = false
	cmd, err := root.ExecuteC()
	code, hint, silent := exitCode(err)
	// Anonymous usage event (MEETSTREAM_TELEMETRY=0 turns it off), sent when the
	// command ends so it knows the result. Help and --version send nothing, as
	// before; a command line cobra rejects is sent as a failed run.
	if commandStarted || err != nil {
		trackRun(cmd, info, err, code, time.Since(start))()
	}
	if err == nil || silent {
		return code
	}
	if g.JSON {
		out := map[string]any{"error": map[string]any{"message": err.Error(), "exit_code": code}}
		if hint != "" {
			out["error"].(map[string]any)["hint"] = hint
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(os.Stdout, string(b))
		return code
	}
	ui.Out = os.Stderr
	ui.Fail(err.Error())
	if hint != "" {
		ui.Note(hint)
	}
	return code
}

// exitCode maps an error to the process exit code and hint (see the package doc).
func exitCode(err error) (code int, hint string, silent bool) {
	if err == nil {
		return 0, "", false
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code, ee.Hint, ee.Silent
	}
	if isUsageError(err) {
		return 2, "", false
	}
	return 1, "", false
}

func isUsageError(err error) bool {
	msg := err.Error()
	for _, p := range []string{"unknown command", "unknown flag", "unknown shorthand", "accepts ", "requires ", "requires at least", "required flag"} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}
