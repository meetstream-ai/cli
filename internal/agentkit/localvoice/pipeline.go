package localvoice

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Conn is the media leg (relay.MediaLeg); tests use a fake.
type Conn interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	WriteBinary(ctx context.Context, b []byte) error
	WriteJSON(ctx context.Context, v any) error
}

type Engines struct {
	STT   STT
	Brain Brain
	TTS   TTS // nil when voice is off
}

type Options struct {
	// Voice on: spoken answers (and chat answers in chat). Off: chat only.
	Voice bool
	// Names the bot answers to in a group meeting ("mia"); in a 1:1 it always answers.
	Names []string
	// Lead is how far ahead of real time speech is sent (the bot schedules
	// at most 250 ms ahead; the relay holds 2 s). Default 200 ms.
	Lead time.Duration
	// Event reports metadata (timings, counts), never transcript text.
	Event func(kind string, fields map[string]any)
}

const maxHistory = 40

type turn struct {
	line  Line
	chat  bool
	t0    time.Time // end of speech, or chat arrival
	sttMs int64
}

type utterance struct {
	pcm     []int16
	speaker string
	t0      time.Time
}

type pipeline struct {
	conn         Conn
	eng          Engines
	opt          Options
	mu           sync.Mutex
	participants int
	history      []Line
	cancelReply  context.CancelFunc
	speaking     bool
	interrupted  bool
}

func (p *pipeline) event(kind string, f map[string]any) {
	if p.opt.Event != nil {
		p.opt.Event(kind, f)
	}
}

// Run serves one bot until the relay ends the media leg or ctx ends.
func Run(ctx context.Context, conn Conn, eng Engines, opt Options) error {
	if opt.Lead <= 0 {
		opt.Lead = 200 * time.Millisecond
	}
	if !opt.Voice {
		eng.TTS = nil
	}
	p := &pipeline{conn: conn, eng: eng, opt: opt}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	utterances := make(chan utterance, 4)
	turns := make(chan turn, 8)
	go p.transcribe(ctx, utterances, turns)
	go p.answer(ctx, turns)
	vad := NewVAD()
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil || websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				return nil
			}
			return err
		}
		if typ == websocket.MessageBinary {
			a, ok := ParseLiveAudio(b)
			if !ok {
				continue
			}
			pcm := Resample(Mono(a.PCM, a.Channels), a.Rate, sttRate)
			for _, e := range vad.Feed(pcm, a.SpeakerName) {
				if e.Start {
					p.bargeIn()
					continue
				}
				select {
				case utterances <- utterance{pcm: e.Utterance, speaker: e.Speaker, t0: time.Now()}:
				default:
					p.event("local_dropped", map[string]any{"reason": "stt_busy"})
				}
			}
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		if t, _ := m["t"].(string); t != "" {
			if t == "media_end" {
				return nil
			}
			if t == "stats" {
				p.event("local_stats", m)
			}
			continue
		}
		name, _ := m["command"].(string)
		if name == "" {
			name, _ = m["type"].(string)
		}
		switch name {
		case "participant_update":
			if n, ok := m["count"].(float64); ok {
				p.mu.Lock()
				p.participants = int(n)
				p.mu.Unlock()
			}
		case "meeting_chat":
			text, _ := m["text"].(string)
			sender, _ := m["sender"].(string)
			if text = strings.TrimSpace(text); text != "" {
				select {
				case turns <- turn{line: Line{Speaker: orUnknown(sender), Text: text}, chat: true, t0: time.Now()}:
				default:
				}
			}
		}
	}
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "Someone"
	}
	return s
}

func (p *pipeline) transcribe(ctx context.Context, in <-chan utterance, out chan<- turn) {
	for {
		select {
		case <-ctx.Done():
			return
		case u := <-in:
			t := time.Now()
			text, err := p.eng.STT.Transcribe(ctx, u.pcm)
			if err != nil {
				p.event("local_error", map[string]any{"stage": "stt", "error": err.Error()})
				continue
			}
			if text == "" {
				continue
			}
			select {
			case out <- turn{line: Line{Speaker: orUnknown(u.speaker), Text: text}, t0: u.t0, sttMs: time.Since(t).Milliseconds()}:
			case <-ctx.Done():
				return
			}
		}
	}
}

var wordRE = regexp.MustCompile(`[\p{L}\p{N}']+`)

// addressed: a 1:1 meeting, or one of the bot's names is a word in the line.
func (p *pipeline) addressed(text string) bool {
	p.mu.Lock()
	n := p.participants
	p.mu.Unlock()
	if n > 0 && n <= 2 {
		return true
	}
	for _, w := range wordRE.FindAllString(strings.ToLower(text), -1) {
		for _, name := range p.opt.Names {
			if w == strings.ToLower(name) {
				return true
			}
		}
	}
	return false
}

func (p *pipeline) remember(l Line) []Line {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.history = append(p.history, l)
	if len(p.history) > maxHistory {
		p.history = p.history[len(p.history)-maxHistory:]
	}
	return append([]Line(nil), p.history...)
}

func (p *pipeline) answer(ctx context.Context, turns <-chan turn) {
	for {
		var t turn
		select {
		case <-ctx.Done():
			return
		case t = <-turns:
		}
		history := p.remember(t.line)
		if !p.addressed(t.line.Text) {
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		p.mu.Lock()
		p.cancelReply, p.interrupted = cancel, false
		p.mu.Unlock()
		said, first, err := p.reply(rctx, history, t)
		cancel()
		p.mu.Lock()
		p.cancelReply, p.speaking = nil, false
		interrupted := p.interrupted
		p.mu.Unlock()
		if interrupted {
			// Sent after the reply stopped writing, so no speech follows it;
			// the relay and the bot drop what they still hold.
			_ = p.conn.WriteJSON(ctx, map[string]any{"command": "interrupt"})
			p.event("local_barge_in", map[string]any{})
		}
		if said != "" {
			p.remember(Line{Text: said})
		}
		f := map[string]any{"chat": t.chat, "stt_ms": t.sttMs, "first_audio_ms": first, "total_ms": time.Since(t.t0).Milliseconds(), "interrupted": interrupted}
		if err != nil && !errors.Is(err, context.Canceled) {
			f["error"] = err.Error()
			p.event("local_error", map[string]any{"stage": "reply", "error": err.Error()})
		}
		p.event("local_turn", f)
	}
}

var sentenceEnd = regexp.MustCompile(`[.!?](\s|$)|\n`)

// reply streams the brain's answer. Voice on and a spoken question: each
// sentence is spoken as soon as it is complete. Otherwise the whole answer
// goes to meeting chat. Returns what was said and the ms to first audio.
func (p *pipeline) reply(ctx context.Context, history []Line, t turn) (string, int64, error) {
	deltas := make(chan string, 16)
	errc := make(chan error, 1)
	go func() { errc <- p.eng.Brain.Reply(ctx, history, deltas) }()
	speak := p.eng.TTS != nil && !t.chat
	var all, pending strings.Builder
	var first int64 = -1
	var clock *playout
	flush := func(final bool) error {
		for {
			s := pending.String()
			loc := sentenceEnd.FindStringIndex(s)
			if loc == nil && !(final && strings.TrimSpace(s) != "") {
				return nil
			}
			cut := len(s)
			if loc != nil {
				cut = loc[1]
			}
			sentence := strings.TrimSpace(s[:cut])
			pending.Reset()
			pending.WriteString(s[cut:])
			if sentence == "" {
				continue
			}
			pcm, rate, err := p.eng.TTS.Speak(ctx, sentence)
			if err != nil {
				return err
			}
			if clock == nil {
				clock = &playout{start: time.Now(), lead: p.opt.Lead}
				p.mu.Lock()
				p.speaking = true
				p.mu.Unlock()
				first = time.Since(t.t0).Milliseconds()
			}
			if err := clock.send(ctx, p.conn, rate, pcm); err != nil {
				return err
			}
		}
	}
	for d := range deltas {
		all.WriteString(d)
		if speak {
			pending.WriteString(d)
			if err := flush(false); err != nil {
				return all.String(), first, err
			}
		}
	}
	if err := <-errc; err != nil {
		return all.String(), first, err
	}
	text := strings.TrimSpace(all.String())
	if text == "" {
		return "", first, nil
	}
	if speak {
		return text, first, flush(true)
	}
	if len(text) > 1000 {
		text = text[:1000]
	}
	return text, first, p.conn.WriteJSON(ctx, map[string]any{"command": "sendmsg", "message": text})
}

// playout sends speech in 20 ms frames, at most Lead ahead of real time.
type playout struct {
	start time.Time
	lead  time.Duration
	sent  time.Duration
}

func (c *playout) send(ctx context.Context, conn Conn, rate int, pcm []int16) error {
	step := rate / 50
	for i := 0; i < len(pcm); i += step {
		frame := pcm[i:min(i+step, len(pcm))]
		if wait := time.Until(c.start.Add(c.sent - c.lead)); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := conn.WriteBinary(ctx, PlayAudioFrame(rate, frame)); err != nil {
			return err
		}
		c.sent += time.Duration(len(frame)) * time.Second / time.Duration(rate)
	}
	return nil
}

// bargeIn: someone started talking while the bot speaks; stop the reply.
// answer() then tells the bot to drop what it queued.
func (p *pipeline) bargeIn() {
	p.mu.Lock()
	cancel, speaking := p.cancelReply, p.speaking
	if speaking {
		p.interrupted = true
	}
	p.mu.Unlock()
	if !speaking || cancel == nil {
		return
	}
	cancel()
}
