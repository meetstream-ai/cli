package localvoice

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// STT turns one utterance (16 kHz mono) into text.
type STT interface {
	Transcribe(ctx context.Context, pcm16k []int16) (string, error)
}

// Line is one line of the meeting as the brain sees it.
type Line struct{ Speaker, Text string }

// Brain answers the latest line; it streams text deltas into out and closes it.
type Brain interface {
	Reply(ctx context.Context, history []Line, out chan<- string) error
}

// TTS speaks one sentence: mono PCM and its rate.
type TTS interface {
	Speak(ctx context.Context, text string) ([]int16, int, error)
}

var loopback = &http.Client{Timeout: 0}

// WhisperServer is whisper.cpp's `whisper-server` on loopback
// (`whisper-server -m ggml-base.en.bin --port 8178`).
type WhisperServer struct{ URL string }

func (w WhisperServer) Transcribe(ctx context.Context, pcm []int16) (string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	f, _ := mw.CreateFormFile("file", "utterance.wav")
	_, _ = f.Write(WAV(pcm, sttRate))
	_ = mw.WriteField("response_format", "json")
	_ = mw.WriteField("temperature", "0.0")
	_ = mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(w.URL, "/")+"/inference", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := loopback.Do(req)
	if err != nil {
		return "", fmt.Errorf("whisper-server: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("whisper-server: HTTP %d", res.StatusCode)
	}
	var out struct{ Text string }
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("whisper-server: %w", err)
	}
	return cleanTranscript(out.Text), nil
}

// cleanTranscript drops whisper's non-speech tags ([BLANK_AUDIO], (music)).
func cleanTranscript(s string) string {
	s = strings.TrimSpace(s)
	for _, open := range []string{"[", "("} {
		close := map[string]string{"[": "]", "(": ")"}[open]
		for {
			i := strings.Index(s, open)
			j := strings.Index(s, close)
			if i < 0 || j < i {
				break
			}
			s = strings.TrimSpace(s[:i] + s[j+1:])
		}
	}
	return s
}

// Ollama streams /api/chat from a local model.
type Ollama struct {
	URL, Model, System string
}

func (o Ollama) Reply(ctx context.Context, history []Line, out chan<- string) error {
	defer close(out)
	msgs := []map[string]string{{"role": "system", "content": o.System}}
	for _, l := range history {
		role, content := "user", l.Speaker+": "+l.Text
		if l.Speaker == "" {
			role, content = "assistant", l.Text
		}
		msgs = append(msgs, map[string]string{"role": role, "content": content})
	}
	b, _ := json.Marshal(map[string]any{"model": o.Model, "messages": msgs, "stream": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.URL, "/")+"/api/chat", bytes.NewReader(b))
	if err != nil {
		return err
	}
	res, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("ollama: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("ollama: HTTP %d (is the model pulled? ollama pull %s)", res.StatusCode, o.Model)
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var ev struct {
			Message struct{ Content string }
			Done    bool
			Error   string
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		if ev.Error != "" {
			return errors.New("ollama: " + ev.Error)
		}
		if ev.Message.Content != "" {
			select {
			case out <- ev.Message.Content:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if ev.Done {
			return nil
		}
	}
	return sc.Err()
}

// Bridge is the user's agent CLI through the local bridge (`agent serve`'s
// loopback port and internal token): one bridge session per bot.
type Bridge struct {
	URL, Token, SessionID, Instructions, Access string
	started                                     bool
}

func (b *Bridge) post(ctx context.Context, path string, body any) (*http.Response, error) {
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(b.URL, "/")+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.Token)
	req.Header.Set("Content-Type", "application/json")
	return loopback.Do(req)
}

func (b *Bridge) Reply(ctx context.Context, history []Line, out chan<- string) error {
	defer close(out)
	if !b.started {
		res, err := b.post(ctx, "/v1/session/start", map[string]any{"session_id": b.SessionID, "instructions": b.Instructions, "access": b.Access})
		if err != nil {
			return fmt.Errorf("agent: %w", err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("agent: session start HTTP %d", res.StatusCode)
		}
		b.started = true
	}
	// The bridge keeps its own session memory; send the lines since the bot last spoke.
	var msgs []map[string]any
	for i := len(history) - 1; i >= 0 && history[i].Speaker != ""; i-- {
		msgs = append([]map[string]any{{"speaker": history[i].Speaker, "text": history[i].Text}}, msgs...)
	}
	if len(msgs) == 0 {
		return nil
	}
	res, err := b.post(ctx, "/v1/turn", map[string]any{"session_id": b.SessionID, "messages": msgs})
	if err != nil {
		return fmt.Errorf("agent: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("agent: turn HTTP %d", res.StatusCode)
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev["type"] {
		case "delta":
			if t, _ := ev["text"].(string); t != "" {
				select {
				case out <- t:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		case "error":
			return fmt.Errorf("agent: %v", ev["code"])
		case "done":
			return nil
		}
	}
	return sc.Err()
}

func (b *Bridge) End() {
	if b.started {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if res, err := b.post(ctx, "/v1/session/end", map[string]any{"session_id": b.SessionID}); err == nil {
			res.Body.Close()
		}
	}
}

// Piper runs `piper --model X --output-raw` per sentence (raw mono s16le at
// the voice's sample rate, from the model's .onnx.json).
type Piper struct {
	Binary, Model string
	rate          int
}

func (p *Piper) Rate() int {
	if p.rate == 0 {
		p.rate = 22050
		if b, err := os.ReadFile(p.Model + ".json"); err == nil {
			var cfg struct {
				Audio struct {
					SampleRate int `json:"sample_rate"`
				} `json:"audio"`
			}
			if json.Unmarshal(b, &cfg) == nil && cfg.Audio.SampleRate > 0 {
				p.rate = cfg.Audio.SampleRate
			}
		}
	}
	return p.rate
}

func (p *Piper) Speak(ctx context.Context, text string) ([]int16, int, error) {
	cmd := exec.CommandContext(ctx, p.Binary, "--model", p.Model, "--output-raw")
	cmd.Stdin = strings.NewReader(text + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, 0, fmt.Errorf("piper: %w", err)
	}
	pcm := make([]int16, len(raw)/2)
	_ = binary.Read(bytes.NewReader(raw[:2*len(pcm)]), binary.LittleEndian, pcm)
	return pcm, p.Rate(), nil
}
