package cli

import (
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/meetstream-ai/cli/internal/ui"
)

// "All local" in setup (MS-2373, preview). Hidden until the relay's media
// legs and create_bot's agent_kit are on: the row stays disabled ("coming")
// unless MEETSTREAM_ALL_LOCAL=1. It reuses the local agent's steps (your
// agent CLI is the brain), adds the engines step, and creates no MIA agent:
// a bot sent with agent_kit talks to this computer through the relay.

const modeAllLocal = "all-local"

func allLocalPreview() bool { return os.Getenv("MEETSTREAM_ALL_LOCAL") == "1" }

// modeID is step 1's row for the current choice.
func (w *setupWizard) modeID() string {
	if w.allLocal {
		return modeAllLocal
	}
	return w.mode
}

// restoreAllLocal picks the last setup's all-local answers back up.
func (w *setupWizard) restoreAllLocal() {
	if w.last == nil || w.last.LocalVoice == "" || !allLocalPreview() || w.modeFlag {
		return
	}
	w.allLocal = true
	w.local.applySaved(w.last, func(string) bool { return false })
}

type engineCheck struct {
	name, state, hint string
	ok                bool
}

// localEngines reports what is installed and reachable (no downloads here;
// setup shows each size and the command before anything is fetched).
func (w *setupWizard) localEngines() []engineCheck {
	reach := func(u string) bool {
		c := &http.Client{Timeout: 2 * time.Second}
		res, err := c.Get(u)
		if err != nil {
			return false
		}
		res.Body.Close()
		return true
	}
	found := func(bin string) bool { _, err := exec.LookPath(bin); return err == nil }
	var out []engineCheck
	whisper := engineCheck{name: "Ears: whisper.cpp (whisper-server)", ok: reach(w.local.whisperURL)}
	switch {
	case whisper.ok:
		whisper.state = "running at " + w.local.whisperURL
	case found("whisper-server"):
		whisper.state, whisper.hint = "installed, not running", "whisper-server -m ggml-base.en.bin --port 8178   (model 142 MB)"
	default:
		whisper.state, whisper.hint = "not installed", "brew install whisper-cpp   then: whisper-server -m ggml-base.en.bin --port 8178"
	}
	out = append(out, whisper)
	if w.local.brain == "ollama" {
		o := engineCheck{name: "Brain: Ollama " + w.local.ollamaModel, ok: reach(w.local.ollamaURL + "/api/tags")}
		if o.ok {
			o.state = "running"
		} else {
			o.state, o.hint = "not running", "brew install ollama && ollama pull "+w.local.ollamaModel+"   (llama3.2:3b is 2 GB)"
		}
		out = append(out, o)
	} else {
		out = append(out, engineCheck{name: "Brain: your agent CLI", ok: true, state: "the agent picked above"})
	}
	if w.local.voice == "on" {
		p := engineCheck{name: "Voice: Piper", ok: found(w.local.piper) && w.local.model != ""}
		switch {
		case !found(w.local.piper):
			p.state, p.hint = "not installed", "download piper from https://github.com/rhasspy/piper/releases"
		case w.local.model == "":
			p.state, p.hint = "no voice chosen", "download a voice (.onnx + .onnx.json, about 60 MB) and pass --piper-voice"
		default:
			if _, err := os.Stat(w.local.model); err != nil {
				p.ok, p.state, p.hint = false, "voice file missing", w.local.model
			} else {
				p.state = ui.ShortPath(w.local.model)
			}
		}
		out = append(out, p)
	}
	return out
}

// stepLocalEngines asks voice on/off and the brain, then checks the engines.
// Missing engines do not stop setup: serve's pre-flight names them again.
func (w *setupWizard) stepLocalEngines() (bool, menuResult, error) {
	w.step("Ears, brain and voice on this computer")
	asked := false
	if w.interactive && !w.localFlags {
		res, i, err := ask(newStepMenu("How should MIA answer?", "Voice on: it speaks (and can chat)", "Voice off: it answers in meeting chat only").
			at(map[string]int{"on": 0, "off": 1}[w.local.voice]))
		if err != nil || res != menuChosen {
			return true, res, err
		}
		w.local.voice = []string{"on", "off"}[i]
		// Voice on needs a fast first sentence, so a local model is the
		// recommended brain; in chat only, the agent CLI's depth wins.
		agentLabel, ollamaLabel := "Your agent CLI (picked above)", "A local model with Ollama"
		recommended := "agent"
		if w.local.voice == "on" {
			ollamaLabel += " (recommended for voice)"
			recommended = "ollama"
		} else {
			agentLabel += " (recommended for chat)"
		}
		if !w.localFlags && (w.last == nil || w.last.LocalBrain == "") {
			w.local.brain = recommended
		}
		res, i, err = ask(newStepMenu("Brain", agentLabel, ollamaLabel).
			at(map[string]int{"agent": 0, "ollama": 1}[w.local.brain]))
		if err != nil || res != menuChosen {
			return true, res, err
		}
		w.local.brain = []string{"agent", "ollama"}[i]
		asked = true
	}
	if err := w.local.checkChoices(); err != nil {
		return asked, menuQuit, err
	}
	if !g.JSON {
		for _, e := range w.localEngines() {
			if e.ok {
				ui.OK(e.name + "  " + ui.DimStyle.Render(e.state))
			} else {
				ui.Warn(e.name + ": " + e.state)
				if e.hint != "" {
					ui.Command(e.hint)
				}
			}
		}
		ui.Note("Apple Silicon or an NVIDIA GPU is recommended; on a CPU-only computer replies take 3–6 s.")
	}
	return asked, menuChosen, nil
}

// checkChoices validates the answers setup saves (engines are checked by serve).
func (lv *localVoiceOptions) checkChoices() error {
	if lv.voice != "on" && lv.voice != "off" {
		return usageErr("invalid --local-voice", "choose on or off")
	}
	if lv.brain != "agent" && lv.brain != "ollama" {
		return usageErr("invalid --local-brain", "choose agent or ollama")
	}
	return nil
}

func (w *setupWizard) finishAllLocal() error {
	if err := w.saveAnswers(); err != nil {
		return err
	}
	engines := w.localEngines()
	missing := []string{}
	for _, e := range engines {
		if !e.ok {
			missing = append(missing, e.name)
		}
	}
	out := map[string]any{"mode": modeAllLocal, "voice": w.local.voice, "brain": w.local.brain, "device_id": "", "missing": missing,
		"next": "meetstream agent serve"}
	if w.creds != nil {
		out["device_id"] = w.creds.DeviceID
	}
	return emit(out, func() {
		ui.OK("All local is set up on this computer (preview).")
		if len(missing) > 0 {
			ui.Warn("Still missing: " + strings.Join(missing, ", "))
		}
		ui.Note("Start it, then send a bot with agent_kit (device " + orDash(out["device_id"].(string)) + "):")
		ui.Command("meetstream agent serve")
	})
}
