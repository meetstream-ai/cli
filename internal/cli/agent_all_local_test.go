package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"

	kitconfig "github.com/meetstream-ai/cli/internal/agentkit/config"
)

// MS-2373: "All local" stays a disabled "coming" row unless the preview is on.
func TestAllLocalRowIsHiddenUntilPreview(t *testing.T) {
	t.Setenv("MEETSTREAM_ALL_LOCAL", "")
	off := modeMenu(catalogFrom(t, demoCatalog), modeLocal)
	if fmtBools(off.disabled) != "0001" {
		t.Fatalf("preview off: disabled %v", off.disabled)
	}
	t.Setenv("MEETSTREAM_ALL_LOCAL", "1")
	on := modeMenu(catalogFrom(t, demoCatalog), modeAllLocal)
	if fmtBools(on.disabled) != "0000" || on.cursor != 3 {
		t.Fatalf("preview on: disabled %v cursor %d", on.disabled, on.cursor)
	}
	if v := stripANSI(on.View()); !strings.Contains(v, "All local (preview)") || strings.Contains(v, "coming") {
		t.Fatalf("row label:\n%s", v)
	}
}

func TestAllLocalModeFlagNeedsPreview(t *testing.T) {
	cmd := newAgentSetupCmd(BuildInfo{})
	t.Setenv("MEETSTREAM_ALL_LOCAL", "")
	w := &setupWizard{mode: modeAllLocal, voiceKeys: keysMeetStream}
	if err := w.checkFlags(cmd); err == nil {
		t.Fatal("--mode all-local accepted without the preview")
	}
	t.Setenv("MEETSTREAM_ALL_LOCAL", "1")
	w = &setupWizard{mode: modeAllLocal, voiceKeys: keysMeetStream, local: localVoiceOptions{voice: "on", brain: "agent"}}
	if err := w.checkFlags(cmd); err != nil || w.mode != modeLocal || !w.allLocal {
		t.Fatalf("preview on: err %v mode %s allLocal %v", err, w.mode, w.allLocal)
	}
	ids := []string{}
	for _, s := range w.steps() {
		ids = append(ids, s.id)
	}
	if got := strings.Join(ids, ","); got != "mode,agent,model,folder,access,name,test,engines,connect" {
		t.Fatalf("all-local steps = %s (no MIA agent, no voice keys, no calendar yet)", got)
	}
	// Local-voice flags only with --mode all-local.
	cmd2 := newAgentSetupCmd(BuildInfo{})
	_ = cmd2.Flags().Set("local-voice", "off")
	if err := (&setupWizard{mode: modeLocal, voiceKeys: keysMeetStream}).checkFlags(cmd2); err == nil {
		t.Fatal("--local-voice accepted with --mode local-agent")
	}
}

// Only an all-local setup saves local voice; any other setup clears it, so
// serve never turns local voice on by itself after switching back.
func TestAllLocalSavedAnswers(t *testing.T) {
	w := &setupWizard{allLocal: true, local: localVoiceOptions{voice: "off", brain: "ollama", ollamaModel: "qwen2.5:7b", whisperURL: defaultWhisperURL}}
	w.spec.Name = "claude"
	s := w.saved()
	if s.LocalVoice != "off" || s.LocalBrain != "ollama" || s.OllamaModel != "qwen2.5:7b" || s.WhisperURL != "" {
		t.Fatalf("saved %+v", s)
	}
	w2 := &setupWizard{last: &s}
	w2.spec.Name = "claude"
	if c := w2.saved(); c.LocalVoice != "" || c.LocalBrain != "" || c.OllamaModel != "" {
		t.Fatalf("local-agent setup kept local voice: %+v", c)
	}
}

func TestServeLocalVoiceFlags(t *testing.T) {
	cmd := newAgentServeCmd(BuildInfo{})
	for _, name := range []string{"local-voice", "voice", "local-brain", "whisper-url", "piper-voice", "answer-to"} {
		f := cmd.Flags().Lookup(name)
		if f == nil || !f.Hidden {
			t.Fatalf("--%s missing or not hidden", name)
		}
	}
	lv := localVoiceOptions{voice: "on", brain: "agent", whisperURL: "http://example.com:8178", ollamaURL: defaultOllamaURL, piper: "piper"}
	if err := lv.check(); err == nil || !strings.Contains(err.Error(), "on this computer") {
		t.Fatalf("remote engine accepted: %v", err)
	}
	lv.whisperURL, lv.voice, lv.brain = defaultWhisperURL, "off", "ollama"
	if err := lv.check(); err != nil {
		t.Fatalf("voice off needs no Piper: %v", err)
	}
	// Saved all-local answers turn it on unless the flag says otherwise.
	saved := &kitconfig.Setup{LocalVoice: "off", LocalBrain: "ollama", OllamaModel: "m"}
	got := localVoiceOptions{voice: "on", brain: "agent"}
	got.applySaved(saved, func(string) bool { return false })
	if !got.on || got.voice != "off" || got.brain != "ollama" || got.ollamaModel != "m" {
		t.Fatalf("applySaved %+v", got)
	}
	none := localVoiceOptions{}
	none.applySaved(&kitconfig.Setup{}, func(string) bool { return false })
	if none.on {
		t.Fatal("a setup without local voice turned it on")
	}
	_ = cobra.Command{}
}

func TestLocalVoiceLinesHaveNoTranscript(t *testing.T) {
	line, ok := localVoiceLine("local_turn", map[string]any{"bot_id": "b", "stt_ms": 120, "first_audio_ms": 900, "total_ms": 2000})
	if !ok || !strings.Contains(line, "first audio 900 ms") {
		t.Fatalf("line %q", line)
	}
	if safeID("bot/1:x") != "bot_1_x" {
		t.Fatal("safeID")
	}
}
