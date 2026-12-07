package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/spf13/pflag"

	kitconfig "github.com/meetstream-ai/cli/internal/agentkit/config"
	"github.com/meetstream-ai/cli/internal/agentkit/localvoice"
	"github.com/meetstream-ai/cli/internal/agentkit/relay"
)

// All-local MIA (MS-2373, preview): `agent serve --local-voice` takes the
// bots the relay offers this computer and runs their ears (whisper-server),
// brain (your agent CLI through this bridge, or Ollama) and voice (Piper)
// here. Hidden until the relay's media legs are on for everyone.

type localVoiceOptions struct {
	on                                                                    bool
	voice, brain, whisperURL, ollamaURL, ollamaModel, piper, model, names string
}

const (
	defaultWhisperURL  = "http://127.0.0.1:8178"
	defaultOllamaURL   = "http://127.0.0.1:11434"
	defaultOllamaModel = "llama3.2:3b"
)

// localSpeakInstructions keep spoken answers short and plain.
const localSpeakInstructions = "You are MIA, an assistant in a live meeting. Your words are spoken aloud: answer in one to three short sentences, plain text, no markdown, lists or code. If you are unsure, say so briefly."

func addLocalVoiceFlags(f *pflag.FlagSet, lv *localVoiceOptions) {
	f.BoolVar(&lv.on, "local-voice", false, "all local (preview): ears, brain and voice on this computer")
	f.StringVar(&lv.voice, "voice", "on", "all local: on (speaks) or off (answers in meeting chat)")
	f.StringVar(&lv.brain, "local-brain", "agent", "all local: agent (your agent CLI) or ollama")
	f.StringVar(&lv.whisperURL, "whisper-url", defaultWhisperURL, "all local: whisper-server address (loopback)")
	f.StringVar(&lv.ollamaURL, "ollama-url", defaultOllamaURL, "all local: Ollama address (loopback)")
	f.StringVar(&lv.ollamaModel, "ollama-model", defaultOllamaModel, "all local: Ollama model")
	f.StringVar(&lv.piper, "piper", "piper", "all local: Piper binary")
	f.StringVar(&lv.model, "piper-voice", "", "all local: Piper voice model (.onnx)")
	f.StringVar(&lv.names, "answer-to", "mia", "all local: names it answers to in group meetings, comma separated")
	for _, n := range []string{"local-voice", "voice", "local-brain", "whisper-url", "ollama-url", "ollama-model", "piper", "piper-voice", "answer-to"} {
		_ = f.MarkHidden(n)
	}
}

// applySaved fills flags the user did not pass from setup's saved answers.
func (lv *localVoiceOptions) applySaved(s *kitconfig.Setup, changed func(string) bool) {
	if s == nil || s.LocalVoice == "" {
		return
	}
	if !changed("local-voice") {
		lv.on = true
	}
	for flag, pair := range map[string][2]*string{"voice": {&lv.voice, &s.LocalVoice}, "local-brain": {&lv.brain, &s.LocalBrain},
		"ollama-model": {&lv.ollamaModel, &s.OllamaModel}, "piper-voice": {&lv.model, &s.PiperVoice}, "whisper-url": {&lv.whisperURL, &s.WhisperURL}} {
		if !changed(flag) && *pair[1] != "" {
			*pair[0] = *pair[1]
		}
	}
}

// check is the pre-flight: a clear message per missing engine.
func (lv *localVoiceOptions) check() error {
	if lv.voice != "on" && lv.voice != "off" {
		return usageErr("invalid --voice", "choose on or off")
	}
	if lv.brain != "agent" && lv.brain != "ollama" {
		return usageErr("invalid --local-brain", "choose agent or ollama")
	}
	for _, u := range []string{lv.whisperURL, lv.ollamaURL} {
		if !loopbackURL(u) {
			return usageErr("engines must be on this computer: "+u, "use a 127.0.0.1 or localhost address")
		}
	}
	if lv.voice == "on" {
		if _, err := exec.LookPath(lv.piper); err != nil {
			return usageErr("Piper is not installed", "install it (https://github.com/rhasspy/piper/releases) or use --voice off")
		}
		if lv.model == "" {
			return usageErr("no Piper voice", "pass --piper-voice <voice.onnx> (run meetstream agent setup)")
		}
		if _, err := os.Stat(lv.model); err != nil {
			return usageErr("Piper voice not found: "+lv.model, "download a voice (.onnx and .onnx.json)")
		}
	}
	return nil
}

func loopbackURL(u string) bool {
	for _, p := range []string{"http://127.0.0.1:", "http://localhost:", "http://[::1]:"} {
		if strings.HasPrefix(u, p) {
			return true
		}
	}
	return false
}

// localVoiceHandler returns the relay client's OnMediaOffer: one pipeline per
// offered bot, each on its own media leg.
func localVoiceHandler(ctx context.Context, lv localVoiceOptions, cl *relay.Client, creds *relay.Credentials, bridgeURL, internal string,
	event func(string, map[string]any)) func(relay.MediaOffer) {
	var mu sync.Mutex
	active := map[string]bool{}
	return func(offer relay.MediaOffer) {
		mu.Lock()
		if active[offer.BotID] {
			mu.Unlock()
			return
		}
		active[offer.BotID] = true
		mu.Unlock()
		defer func() { mu.Lock(); delete(active, offer.BotID); mu.Unlock() }()
		tok, err := cl.AccessToken(ctx, false)
		if err != nil {
			event("local_error", map[string]any{"bot_id": offer.BotID, "stage": "token", "error": err.Error()})
			return
		}
		leg, err := relay.DialMedia(ctx, creds.RelayURL, tok, offer, []string{"pcm_s16le"})
		if err != nil {
			event("local_error", map[string]any{"bot_id": offer.BotID, "stage": "media", "error": err.Error()})
			return
		}
		defer leg.Close()
		voice := lv.voice == "on" && leg.Welcome["voice"] == "on"
		access, _ := leg.Welcome["access"].(string)
		eng := localvoice.Engines{STT: localvoice.WhisperServer{URL: lv.whisperURL}}
		var bridge *localvoice.Bridge
		if lv.brain == "ollama" {
			eng.Brain = localvoice.Ollama{URL: lv.ollamaURL, Model: lv.ollamaModel, System: localSpeakInstructions}
		} else {
			bridge = &localvoice.Bridge{URL: bridgeURL, Token: internal, SessionID: "local-" + safeID(offer.BotID),
				Instructions: localSpeakInstructions, Access: access}
			eng.Brain = bridge
			defer bridge.End()
		}
		if voice {
			eng.TTS = &localvoice.Piper{Binary: lv.piper, Model: lv.model}
		}
		event("local_bot", map[string]any{"bot_id": offer.BotID, "voice": voice, "brain": lv.brain, "access": access})
		err = localvoice.Run(ctx, leg, eng, localvoice.Options{Voice: voice, Names: splitNames(lv.names),
			Event: func(kind string, f map[string]any) { f["bot_id"] = offer.BotID; event(kind, f) }})
		fields := map[string]any{"bot_id": offer.BotID}
		if err != nil {
			fields["error"] = err.Error()
		}
		event("local_bot_end", fields)
	}
}

func splitNames(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// safeID keeps the bridge's session id pattern ([A-Za-z0-9_-], ≤ 80).
func safeID(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			b[i] = '_'
		}
	}
	if len(b) > 70 {
		b = b[:70]
	}
	return string(b)
}

// localVoiceLine is serve's terminal line for an all-local event (no transcript text).
func localVoiceLine(kind string, f map[string]any) (string, bool) {
	bot := fmt.Sprint(f["bot_id"])
	switch kind {
	case "local_bot":
		return fmt.Sprintf("[local] bot %s connected (voice %v, brain %v, access %v)", bot, map[bool]string{true: "on", false: "off"}[f["voice"] == true], f["brain"], f["access"]), true
	case "local_bot_end":
		if f["error"] != nil {
			return fmt.Sprintf("[local] bot %s ended: %v", bot, f["error"]), true
		}
		return "[local] bot " + bot + " ended", true
	case "local_turn":
		return fmt.Sprintf("[local] answered (stt %v ms, first audio %v ms, total %v ms%s)", f["stt_ms"], f["first_audio_ms"], f["total_ms"],
			map[bool]string{true: ", interrupted", false: ""}[f["interrupted"] == true]), true
	case "local_barge_in":
		return "[local] interrupted by a speaker", true
	case "local_error":
		return fmt.Sprintf("[local] %v failed: %v", f["stage"], f["error"]), true
	}
	return "", false
}
