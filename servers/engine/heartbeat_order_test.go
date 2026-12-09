package engine

import (
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
)

func TestPongBeforePingSendReturns(t *testing.T) {
	opts := config.DefaultServerOptions()
	opts.SetPingInterval(200 * time.Millisecond)
	opts.SetPingTimeout(40 * time.Millisecond)
	server := NewServer(opts)
	network := httptest.NewServer(server)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer func() { release(); server.Close(); network.Close() }()
	pong := make(chan struct{})
	closed := make(chan string, 1)
	var intercepted atomic.Bool
	_ = server.On("connection", func(args ...any) {
		socket := args[0].(Socket)
		_ = socket.On("packetCreate", func(args ...any) {
			if args[0].(*packet.Packet).Type == packet.PING && intercepted.CompareAndSwap(false, true) {
				_ = socket.Once("drain", func(...any) { <-resume })
			}
		})
		_ = socket.Once("heartbeat", func(...any) { close(pong) })
		_ = socket.Once("close", func(args ...any) { closed <- args[0].(string) })
	})
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/engine.io/?EIO=4&transport=websocket", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, frame, readErr := peer.ReadMessage(); readErr != nil || !strings.HasPrefix(string(frame), "0{") {
		t.Fatalf("OPEN=%q error=%v", frame, readErr)
	}
	if _, frame, readErr := peer.ReadMessage(); readErr != nil || string(frame) != "2" {
		t.Fatalf("PING=%q error=%v", frame, readErr)
	}
	if err = peer.WriteMessage(websocket.TextMessage, []byte("3")); err != nil {
		t.Fatal(err)
	}
	readinessWait(t, pong, "accepted PONG while ping send is still running")
	release()
	select {
	case reason := <-closed:
		t.Fatalf("accepted PONG still led to %q before the next ping", reason)
	case <-time.After(2 * opts.PingTimeout()):
	}
}
