package localvoice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeConn is the media leg: tests push bot frames in and read what the kit sent.
type fakeConn struct {
	in     chan []byte // bot → kit (binary or JSON)
	mu     sync.Mutex
	audio  [][]byte
	cmds   []map[string]any
	sentAt []time.Time
}

func newFakeConn() *fakeConn { return &fakeConn{in: make(chan []byte, 4096)} }

func (f *fakeConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case b, ok := <-f.in:
		if !ok {
			return 0, nil, io.EOF
		}
		if b[0] == '{' {
			return websocket.MessageText, b, nil
		}
		return websocket.MessageBinary, b, nil
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}
func (f *fakeConn) WriteBinary(_ context.Context, b []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audio, f.sentAt = append(f.audio, b), append(f.sentAt, time.Now())
	return nil
}
func (f *fakeConn) WriteJSON(_ context.Context, v any) error {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, m)
	return nil
}
func (f *fakeConn) snapshot() ([][]byte, []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.audio...), append([]map[string]any(nil), f.cmds...)
}

func liveFrame(rate int, pcm []int16, speaker string) []byte {
	b := make([]byte, 10+2*len(speaker)+2*len(pcm))
	b[0] = frameLiveAudio
	binary.LittleEndian.PutUint32(b[1:], uint32(rate))
	b[5] = 1
	off := 6
	for _, s := range []string{speaker, speaker} {
		binary.LittleEndian.PutUint16(b[off:], uint16(len(s)))
		copy(b[off+2:], s)
		off += 2 + len(s)
	}
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[off+2*i:], uint16(s))
	}
	return b[:off+2*len(pcm)]
}

// speech feeds 40 ms frames at 24 kHz: a loud tone for dur, then quiet for gap.
func speech(c *fakeConn, dur, gap time.Duration, speaker string) {
	n := 960
	frames := func(d time.Duration, amp float64) {
		for i := 0; i < int(d/(40*time.Millisecond)); i++ {
			pcm := make([]int16, n)
			for j := range pcm {
				pcm[j] = int16(amp * math.Sin(float64(i*n+j)*2*math.Pi*220/24000))
			}
			c.in <- liveFrame(24000, pcm, speaker)
		}
	}
	frames(dur, 8000)
	frames(gap, 20)
}

type fakeSTT struct{ text string }

func (s fakeSTT) Transcribe(context.Context, []int16) (string, error) { return s.text, nil }

type fakeBrain struct {
	reply string
	delay time.Duration
	seen  chan []Line
}

func (b fakeBrain) Reply(ctx context.Context, h []Line, out chan<- string) error {
	defer close(out)
	if b.seen != nil {
		b.seen <- h
	}
	for _, w := range strings.SplitAfter(b.reply, " ") {
		select {
		case out <- w:
		case <-ctx.Done():
			return ctx.Err()
		}
		time.Sleep(b.delay)
	}
	return nil
}

type fakeTTS struct{ dur time.Duration }

func (t fakeTTS) Speak(_ context.Context, text string) ([]int16, int, error) {
	return make([]int16, int(t.dur.Seconds()*22050)), 22050, nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFramesRoundTrip(t *testing.T) {
	pcm := []int16{1, -2, 300, -32768, 32767}
	a, ok := ParseLiveAudio(liveFrame(24000, pcm, "Alice"))
	if !ok || a.Rate != 24000 || a.SpeakerName != "Alice" || len(a.PCM) != 5 || a.PCM[3] != -32768 {
		t.Fatalf("parse = %+v %v", a, ok)
	}
	if _, ok := ParseLiveAudio([]byte{0x04, 1, 2}); ok {
		t.Fatal("short frame accepted")
	}
	b := PlayAudioFrame(22050, pcm)
	if b[0] != 0x02 || binary.LittleEndian.Uint32(b[1:]) != 22050 || b[5] != 1 || len(b) != 6+10 {
		t.Fatal("play frame layout")
	}
	if got := Resample(make([]int16, 480), 24000, 16000); len(got) != 320 {
		t.Fatalf("resample 20 ms 24k→16k = %d samples", len(got))
	}
	if w := WAV([]int16{1, 2}, 16000); string(w[:4]) != "RIFF" || len(w) != 48 {
		t.Fatal("wav header")
	}
}

func TestVADCutsOneUtterance(t *testing.T) {
	v := NewVAD()
	var events []VADEvent
	tone := func(d time.Duration, amp float64) []int16 {
		pcm := make([]int16, int(d.Seconds()*16000))
		for i := range pcm {
			pcm[i] = int16(amp * math.Sin(float64(i)*2*math.Pi*200/16000))
		}
		return pcm
	}
	events = append(events, v.Feed(tone(time.Second, 10), "A")...)
	events = append(events, v.Feed(tone(1200*time.Millisecond, 6000), "A")...)
	events = append(events, v.Feed(tone(700*time.Millisecond, 10), "A")...)
	if len(events) != 2 || !events[0].Start || events[1].Utterance == nil {
		t.Fatalf("events = %d, want start + utterance", len(events))
	}
	got := time.Duration(len(events[1].Utterance)) * time.Second / 16000
	if got < 1200*time.Millisecond || got > 2*time.Second {
		t.Fatalf("utterance %s, want ≈1.2 s of speech + pre-roll + 0.5 s tail", got)
	}
}

func TestVoiceOnSpeaksSentenceBySentence(t *testing.T) {
	c := newFakeConn()
	events := make(chan map[string]any, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Run(ctx, c, Engines{STT: fakeSTT{"MIA what is the plan"}, Brain: fakeBrain{reply: "Ship it today. Then rest."}, TTS: fakeTTS{300 * time.Millisecond}},
		Options{Voice: true, Names: []string{"mia"}, Event: func(k string, f map[string]any) {
			if k == "local_turn" {
				events <- f
			}
		}})
	c.in <- []byte(`{"command":"participant_update","count":5}`)
	speech(c, 800*time.Millisecond, 600*time.Millisecond, "Alice")
	var turn map[string]any
	select {
	case turn = <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no turn")
	}
	audio, cmds := c.snapshot()
	// Two sentences × 300 ms at 22.05 kHz in 20 ms frames = 30 frames.
	if len(audio) != 30 || len(cmds) != 0 {
		t.Fatalf("audio frames %d, commands %v; want 30 frames and no chat", len(audio), cmds)
	}
	if turn["interrupted"] != false || turn["first_audio_ms"].(int64) < 0 {
		t.Fatalf("turn = %v", turn)
	}
	// Paced: 600 ms of speech is not sent in one burst (lead 200 ms).
	c.mu.Lock()
	sent := append([]time.Time(nil), c.sentAt...)
	c.mu.Unlock()
	if span := sent[len(sent)-1].Sub(sent[0]); span < 300*time.Millisecond {
		t.Fatalf("speech sent in %s; want paced near real time", span)
	}
}

func TestNotAddressedInAGroupStaysQuiet(t *testing.T) {
	c := newFakeConn()
	seen := make(chan []Line, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turns := make(chan map[string]any, 4)
	go Run(ctx, c, Engines{STT: fakeSTT{"let us ship on friday"}, Brain: fakeBrain{reply: "ok", seen: seen}, TTS: fakeTTS{100 * time.Millisecond}},
		Options{Voice: true, Names: []string{"mia"}, Event: func(k string, f map[string]any) {
			if k == "local_turn" {
				turns <- f
			}
		}})
	c.in <- []byte(`{"command":"participant_update","count":4}`)
	speech(c, 600*time.Millisecond, 600*time.Millisecond, "Bob")
	time.Sleep(500 * time.Millisecond)
	if audio, cmds := c.snapshot(); len(audio) != 0 || len(cmds) != 0 || len(turns) != 0 {
		t.Fatal("answered a line that did not address it")
	}
	// In a 1:1 it answers without its name, and sees the earlier line as context.
	c.in <- []byte(`{"command":"participant_update","count":2}`)
	speech(c, 600*time.Millisecond, 600*time.Millisecond, "Bob")
	select {
	case h := <-seen:
		if len(h) != 2 || h[0].Speaker != "Bob" {
			t.Fatalf("history = %+v", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer in a 1:1")
	}
}

func TestVoiceOffAndChatAnswerInChat(t *testing.T) {
	c := newFakeConn()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Run(ctx, c, Engines{STT: fakeSTT{"mia summarise"}, Brain: fakeBrain{reply: "Two decisions."}, TTS: fakeTTS{100 * time.Millisecond}},
		Options{Voice: false, Names: []string{"mia"}})
	speech(c, 600*time.Millisecond, 600*time.Millisecond, "Alice")
	waitFor(t, "chat reply", func() bool { _, cmds := c.snapshot(); return len(cmds) == 1 })
	c.in <- []byte(`{"command":"meeting_chat","text":"MIA, and the owner?","sender":"Bob"}`)
	waitFor(t, "second chat reply", func() bool { _, cmds := c.snapshot(); return len(cmds) == 2 })
	audio, cmds := c.snapshot()
	if len(audio) != 0 || cmds[0]["command"] != "sendmsg" || cmds[0]["message"] != "Two decisions." {
		t.Fatalf("voice off sent audio %d / cmds %v", len(audio), cmds)
	}
}

func TestBargeInStopsSpeechAndInterrupts(t *testing.T) {
	c := newFakeConn()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turns := make(chan map[string]any, 4)
	go Run(ctx, c, Engines{STT: fakeSTT{"mia tell me everything"}, Brain: fakeBrain{reply: "One. Two. Three. Four. Five. Six. Seven. Eight."}, TTS: fakeTTS{time.Second}},
		Options{Voice: true, Names: []string{"mia"}, Event: func(k string, f map[string]any) {
			if k == "local_turn" {
				turns <- f
			}
		}})
	speech(c, 600*time.Millisecond, 600*time.Millisecond, "Alice")
	waitFor(t, "speech", func() bool { a, _ := c.snapshot(); return len(a) > 5 })
	speech(c, 400*time.Millisecond, 0, "Bob") // talks over the bot
	var turn map[string]any
	select {
	case turn = <-turns:
	case <-time.After(5 * time.Second):
		t.Fatal("reply did not stop")
	}
	audio, cmds := c.snapshot()
	if turn["interrupted"] != true || len(cmds) == 0 || cmds[0]["command"] != "interrupt" {
		t.Fatalf("turn %v cmds %v", turn, cmds)
	}
	if len(audio) >= 400 { // 8 s of speech = 400 frames if never interrupted
		t.Fatalf("kept speaking: %d frames", len(audio))
	}
}

func TestEngineAdapters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/inference":
			mr, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			fields := map[string]int{}
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(part)
				fields[part.FormName()] = len(b)
			}
			if fields["file"] != 44+2*1600 {
				t.Errorf("wav bytes %d", fields["file"])
			}
			_, _ = w.Write([]byte(`{"text":" [BLANK_AUDIO] Hello there. "}`))
		case "/api/chat":
			for _, d := range []string{"Hi", " there."} {
				b, _ := json.Marshal(map[string]any{"message": map[string]string{"content": d}, "done": false})
				_, _ = w.Write(append(b, '\n'))
			}
			_, _ = w.Write([]byte(`{"done":true}` + "\n"))
		case "/v1/session/start":
			if r.Header.Get("Authorization") != "Bearer internal" {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"agent":"claude"}`))
		case "/v1/turn":
			var body struct {
				Messages []map[string]string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Messages) != 1 || body.Messages[0]["speaker"] != "Bob" {
				t.Errorf("turn messages %v", body.Messages)
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"delta","text":"Done."}` + "\n" + `{"type":"done"}` + "\n"))
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	text, err := WhisperServer{URL: srv.URL}.Transcribe(ctx, make([]int16, 1600))
	if err != nil || text != "Hello there." {
		t.Fatalf("whisper = %q %v", text, err)
	}
	collect := func(b Brain, h []Line) string {
		out := make(chan string, 8)
		errc := make(chan error, 1)
		go func() { errc <- b.Reply(ctx, h, out) }()
		var s strings.Builder
		for d := range out {
			s.WriteString(d)
		}
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
		return s.String()
	}
	if got := collect(Ollama{URL: srv.URL, Model: "llama3.2:3b"}, []Line{{"Bob", "hi"}}); got != "Hi there." {
		t.Fatalf("ollama = %q", got)
	}
	// The bridge gets only the lines since the bot last spoke.
	h := []Line{{"Alice", "old"}, {"", "my old answer"}, {"Bob", "new"}}
	if got := collect(&Bridge{URL: srv.URL, Token: "internal", SessionID: "local-bot1"}, h); got != "Done." {
		t.Fatalf("bridge = %q", got)
	}
}
