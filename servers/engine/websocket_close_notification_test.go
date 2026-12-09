package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWebSocketRawCloseNotification(t *testing.T) {
	for _, action := range []string{"peer_close", "on_close", "do_close"} {
		t.Run(action, func(t *testing.T) {
			server := NewServer(nil)
			network := httptest.NewServer(http.HandlerFunc(server.ServeHTTP))
			t.Cleanup(func() { server.Close(); network.Close() })
			connected := make(chan Socket, 1)
			var raw, transport atomic.Int32
			_ = server.Once("connection", func(args ...any) {
				socket := args[0].(Socket)
				_ = socket.Request().Websocket.Load().On("close", func(...any) { raw.Add(1) })
				_ = socket.Transport().On("close", func(...any) { transport.Add(1) })
				connected <- socket
			})
			peer, _, err := websocket.DefaultDialer.Dial(strings.Replace(network.URL, "http:", "ws:", 1)+"/engine.io/?EIO=4&transport=websocket", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = peer.Close() })
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := peer.ReadMessage(); err != nil {
				t.Fatal(err)
			}
			socket := <-connected
			switch action {
			case "peer_close":
				_ = peer.Close()
			case "on_close":
				socket.Transport().OnClose()
			default:
				socket.Transport().Close()
			}
			time.Sleep(30 * time.Millisecond)
			wantRaw := int32(1)
			if action == "on_close" {
				wantRaw = 0
			}
			if raw.Load() != wantRaw || transport.Load() != 1 {
				t.Fatalf("raw=%d want=%d transport=%d", raw.Load(), wantRaw, transport.Load())
			}
		})
	}
}
