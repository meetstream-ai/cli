package localvoice_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/meetstream-ai/cli/internal/agentkit/localvoice"
	"github.com/meetstream-ai/cli/internal/agentkit/relay"
)

// TestAllLocalThroughRealRelay runs the kit (relay client, media leg,
// pipeline with stand-in engines) against the real agent-relay binary from
// meetstream-codebase (src/containers/agent_relay, MS-2373) and a fake
// GMeet-shaped bot. Set MEETSTREAM_RELAY_BIN to the built binary to run it.

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func jwks(k *ecdsa.PrivateKey, kid string) string {
	d, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{"kty": "EC", "crv": "P-256", "kid": kid, "alg": "ES256", "use": "sig",
		"x": b64(k.X.FillBytes(make([]byte, 32))), "y": b64(k.Y.FillBytes(make([]byte, 32)))}}})
	return string(d)
}

func sign(k *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": kid, "typ": "JWT"})
	p, _ := json.Marshal(claims)
	u := b64(h) + "." + b64(p)
	d := sha256.Sum256([]byte(u))
	r, s, _ := ecdsa.Sign(rand.Reader, k, d[:])
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return u + "." + b64(sig)
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type stt struct{}

func (stt) Transcribe(context.Context, []int16) (string, error) { return "MIA, are we on track?", nil }

type brain struct{}

func (brain) Reply(ctx context.Context, _ []localvoice.Line, out chan<- string) error {
	defer close(out)
	for _, w := range []string{"Yes, ", "we are. ", "Two items left."} {
		out <- w
	}
	return nil
}

type tts struct{}

func (tts) Speak(context.Context, string) ([]int16, int, error) {
	return make([]int16, 22050/2), 22050, nil
} // 500 ms

func TestAllLocalThroughRealRelay(t *testing.T) {
	bin := os.Getenv("MEETSTREAM_RELAY_BIN")
	if bin == "" {
		t.Skip("set MEETSTREAM_RELAY_BIN to a built agent-relay to run this end to end")
	}
	dev, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	botKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	port, internal := freePort(t), freePort(t)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "RELAY_INTERNAL_HMAC_KEY=local-e2e-only-hmac-key-0123456789abcdef",
		"RELAY_JWKS_JSON="+jwks(dev, "d1"), "RELAY_ISSUER=local", fmt.Sprintf("RELAY_PUBLIC_ADDR=127.0.0.1:%d", port),
		fmt.Sprintf("RELAY_INTERNAL_ADDR=127.0.0.1:%d", internal), "RELAY_INTERNAL_TLS=off", "RELAY_MEDIA_ENABLED=on",
		"RELAY_BOT_JWKS_JSON="+jwks(botKey, "b1"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	base := fmt.Sprintf("ws://127.0.0.1:%d", port)
	for i := 0; ; i++ {
		if res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port)); err == nil {
			res.Body.Close()
			break
		}
		if i > 50 {
			t.Fatal("relay did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The kit: the CLI's relay client with caps media.v1 and the pipeline.
	turns := make(chan map[string]any, 4)
	var wg sync.WaitGroup
	creds := &relay.Credentials{DeviceID: "dev_1", RelayURL: base + "/v1/connect"}
	hello := relay.HelloFields("claude", "Claude Code", "ok", "readonly")
	hello["caps"] = []string{"bridge.v1", relay.MediaCap}
	cl := &relay.Client{Creds: creds, Bridge: http.NotFoundHandler(), Hello: hello,
		Refresh: func(context.Context, string, string, string) (*relay.Tokens, error) {
			now := time.Now()
			tok := sign(dev, "d1", map[string]any{"iss": "local", "aud": "https://relay.meetstream.ai", "scope": "local_agent",
				"sub": "u1", "did": "dev_1", "jti": "x", "iat": now.Unix(), "exp": now.Add(15 * time.Minute).Unix()})
			return &relay.Tokens{AccessToken: tok, RefreshToken: "r", ExpiresAt: now.Add(15 * time.Minute)}, nil
		}}
	connected := make(chan struct{}, 1)
	cl.OnState = func(on bool, _ string) {
		if on {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	}
	cl.OnMediaOffer = func(o relay.MediaOffer) {
		wg.Add(1)
		defer wg.Done()
		tok, err := cl.AccessToken(ctx, false)
		if err != nil {
			t.Error(err)
			return
		}
		leg, err := relay.DialMedia(ctx, creds.RelayURL, tok, o, []string{"pcm_s16le"})
		if err != nil {
			t.Error(err)
			return
		}
		defer leg.Close()
		_ = localvoice.Run(ctx, leg, localvoice.Engines{STT: stt{}, Brain: brain{}, TTS: tts{}}, localvoice.Options{Voice: leg.Welcome["voice"] == "on",
			Names: []string{"mia"}, Event: func(k string, f map[string]any) {
				if k == "local_turn" {
					turns <- f
				}
			}})
	}
	go func() { _ = cl.Run(ctx) }()
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("kit did not connect")
	}

	// The bot: GMeet's two sockets, with the per-bot token in a header.
	now := time.Now().Unix()
	botTok := sign(botKey, "b1", map[string]any{"iss": "local", "aud": "relay-bot", "scope": "relay_bot", "sub": "u1", "did": "dev_1",
		"bid": "bot-1", "acc": "readonly", "voice": "on", "jti": "j1", "iat": now, "exp": now + 3600})
	dial := func(path string) *websocket.Conn {
		c, _, err := websocket.Dial(ctx, base+path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + botTok}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		return c
	}
	control, audio := dial("/v1/bot/bot-1/bridge"), dial("/v1/bot/bot-1/bridge/audio")
	_ = control.Write(ctx, websocket.MessageText, []byte(`{"type":"ready","playback_feedback":true,"bot_id":"bot-1"}`))
	_ = control.Write(ctx, websocket.MessageText, []byte(`{"command":"participant_update","count":4}`))
	time.Sleep(300 * time.Millisecond) // the kit dials its media leg

	// 0.8 s of speech then silence, in real time (40 ms frames at 24 kHz).
	frame := func(i int, amp float64) []byte {
		b := make([]byte, 10+2*5+1920)
		b[0] = 0x04
		binary.LittleEndian.PutUint32(b[1:], 24000)
		b[5] = 1
		binary.LittleEndian.PutUint16(b[6:], 5)
		copy(b[8:], "Alice")
		binary.LittleEndian.PutUint16(b[13:], 5)
		copy(b[15:], "Alice")
		for j := 0; j < 960; j++ {
			binary.LittleEndian.PutUint16(b[20+2*j:], uint16(int16(amp*math.Sin(float64(i*960+j)*2*math.Pi*220/24000))))
		}
		return b
	}
	var speechEndNs atomic.Int64
	go func() {
		for i := 0; i < 50; i++ {
			amp := 8000.0
			if i >= 20 {
				amp = 20
			}
			if i == 20 {
				speechEndNs.Store(time.Now().UnixNano())
			}
			_ = audio.Write(ctx, websocket.MessageBinary, frame(i, amp))
			time.Sleep(40 * time.Millisecond)
		}
	}()
	// What the bot hears back on its control socket: 0x02 play-audio frames.
	var first time.Time
	samples := 0
	for samples < 2*22050/2 {
		typ, b, err := control.Read(ctx)
		if err != nil {
			t.Fatalf("bot read: %v (got %d samples)", err, samples)
		}
		if typ != websocket.MessageBinary {
			continue
		}
		if b[0] != 0x02 || binary.LittleEndian.Uint32(b[1:]) != 22050 || b[5] != 1 {
			t.Fatalf("bad play frame % x", b[:6])
		}
		if first.IsZero() {
			first = time.Now()
		}
		samples += (len(b) - 6) / 2
	}
	turn := <-turns
	speechEnd := time.Unix(0, speechEndNs.Load())
	t.Logf("end of speech → first audio at the bot: %s (VAD 500 ms + relay both ways; engines are stand-ins); turn %v",
		first.Sub(speechEnd).Round(time.Millisecond), turn)
	if d := first.Sub(speechEnd); d > 1500*time.Millisecond {
		t.Fatalf("first audio %s after speech ended", d)
	}
	cancel()
	wg.Wait()
}
