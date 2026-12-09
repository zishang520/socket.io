package engine

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestStreamDrainCloseDoesNotPublishReady(t *testing.T) {
	for _, name := range []string{transports.WEBSOCKET, transports.WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet[transports.TransportCtor](WebSocket, WebTransport))
			opts.SetPingInterval(time.Hour)
			s := NewServer(opts)
			t.Cleanup(func() { s.Close() })
			connected := make(chan Socket, 1)
			_ = s.Once("connection", func(args ...any) { connected <- args[0].(Socket) })
			var peer readinessConnection
			if name == transports.WEBTRANSPORT {
				peer = readinessWebTransport(t, s)
				readinessWrite(t, peer, "0")
			} else {
				network := httptest.NewServer(s)
				t.Cleanup(network.Close)
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				peer = conn
			}
			_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, data, err := peer.ReadMessage(); err != nil || !bytes.HasPrefix(data, []byte(`0{"`)) {
				t.Fatalf("OPEN=%q error=%v", data, err)
			}
			var socket Socket
			select {
			case socket = <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("connection was not published")
			}
			transport := socket.Transport()
			var closing atomic.Bool
			unexpectedReady := make(chan struct{}, 1)
			_ = transport.On("ready", func(...any) {
				if closing.Load() {
					select {
					case unexpectedReady <- struct{}{}:
					default:
					}
				}
			})
			closedInDrain := make(chan struct{})
			socket.Send(strings.NewReader("closing"), nil, func(transport transports.Transport) {
				closing.Store(true)
				transport.Close()
				close(closedInDrain)
			})
			readinessWait(t, closedInDrain, "close from send callback")
			select {
			case <-unexpectedReady:
				t.Fatal("transport emitted ready after its drain callback closed it")
			case <-time.After(50 * time.Millisecond):
			}
			if transport.ReadyState() != "closed" || transport.Writable() {
				t.Fatalf("closed transport state=%s writable=%v", transport.ReadyState(), transport.Writable())
			}
		})
	}
}
