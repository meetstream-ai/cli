package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

// MS-2373 all-local MIA: the relay offers a bot on the control connection
// (media_offer) and the kit dials one media leg per bot (PROTOCOL.md §4 in
// meetstream-codebase src/containers/agent_relay).

const (
	MediaSubprotocol = "meetstream.media.v1"
	MediaCap         = "media.v1"
)

// MediaOffer is a bot waiting for this computer.
type MediaOffer struct {
	BotID, MediaID string
}

// MediaURL is the media endpoint next to the relay's /v1/connect.
func MediaURL(connect string) (string, error) {
	if err := CheckURL(connect); err != nil {
		return "", err
	}
	u, _ := url.Parse(connect)
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1/connect") + "/v1/media"
	u.RawQuery = ""
	return u.String(), nil
}

// MediaLeg is one bot's audio and commands. One reader, any number of writers.
type MediaLeg struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	// Welcome is the relay's media_welcome: bot_id, codec, voice, access, format.
	Welcome map[string]any
}

// DialMedia opens the media leg for an offer and waits for media_welcome.
func DialMedia(ctx context.Context, connectURL, accessToken string, offer MediaOffer, codecs []string) (*MediaLeg, error) {
	u, err := MediaURL(connectURL)
	if err != nil {
		return nil, err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+accessToken)
	conn, res, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h, Subprotocols: []string{MediaSubprotocol}})
	if err != nil {
		if res != nil {
			return nil, fmt.Errorf("media leg refused (%d)", res.StatusCode)
		}
		return nil, err
	}
	conn.SetReadLimit(1 << 20)
	m := &MediaLeg{conn: conn}
	if err := m.WriteJSON(ctx, map[string]any{"v": 1, "t": "media_hello", "media_id": offer.MediaID, "codecs": codecs}); err != nil {
		conn.CloseNow()
		return nil, err
	}
	typ, b, err := conn.Read(ctx)
	if err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("media leg closed before welcome (%d)", websocket.CloseStatus(err))
	}
	if typ != websocket.MessageText || json.Unmarshal(b, &m.Welcome) != nil || m.Welcome["t"] != "media_welcome" {
		conn.CloseNow()
		return nil, errors.New("relay sent something other than media_welcome")
	}
	return m, nil
}

func (m *MediaLeg) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	return m.conn.Read(ctx)
}

func (m *MediaLeg) WriteBinary(ctx context.Context, b []byte) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.conn.Write(ctx, websocket.MessageBinary, b)
}

func (m *MediaLeg) WriteJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.conn.Write(ctx, websocket.MessageText, b)
}

func (m *MediaLeg) Close() { _ = m.conn.Close(websocket.StatusNormalClosure, "") }
