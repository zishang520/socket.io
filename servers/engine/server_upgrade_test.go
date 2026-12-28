package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
)

// countingResponseWriter counts calls to WriteHeader.
type countingResponseWriter struct {
	header       http.Header
	writeHeaders int
}

func (w *countingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *countingResponseWriter) WriteHeader(int) { w.writeHeaders++ }

func (w *countingResponseWriter) Write(b []byte) (int, error) { return len(b), nil }

func TestFailedUpgradeWritesHeaderOnce(t *testing.T) {
	s := NewServer(nil)

	// missing Sec-WebSocket-Version so the gorilla handshake fails
	req := httptest.NewRequest(http.MethodGet, "/engine.io/?EIO=4&transport=websocket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	w := &countingResponseWriter{}
	s.ServeHTTP(w, req)

	if w.writeHeaders != 1 {
		t.Fatalf("WriteHeader called %d times on a failed upgrade, want 1", w.writeHeaders)
	}
}

func TestWebSocketUpgradeRejectsProtocolChange(t *testing.T) {
	for _, version := range []string{"3", "4"} {
		t.Run("EIO"+version, func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetAllowEIO3(true)
			s := NewServer(opts)
			defer s.Close()
			network := httptest.NewServer(s)
			defer network.Close()
			connected := make(chan Socket, 1)
			_ = s.Once("connection", func(args ...any) { connected <- args[0].(Socket) })
			network.Client().Timeout = 3 * time.Second
			response, err := network.Client().Get(network.URL + "/?EIO=" + version + "&transport=polling")
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var client Socket
			select {
			case client = <-connected:
			case <-time.After(3 * time.Second):
				t.Fatal("missing polling connection")
			}
			queries := []string{"EIO=4&"}
			if version == "4" {
				queries = []string{"EIO=3&", ""}
			}
			for _, query := range queries {
				peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?"+query+"transport=websocket&sid="+client.Id(), nil)
				if err != nil {
					t.Fatal(err)
				}
				_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
				_ = peer.WriteMessage(websocket.TextMessage, []byte("2probe"))
				_, data, err := peer.ReadMessage()
				_ = peer.Close()
				if err == nil || client.Upgrading() || client.Upgraded() || client.ReadyState() != "open" || client.Transport().Name() != "polling" {
					t.Fatalf("query=%q unexpected upgrade response=%q error=%v", query, data, err)
				}
			}
		})
	}
}
