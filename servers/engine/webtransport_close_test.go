package engine

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestWebTransportStreamCloseReleasesSession(t *testing.T) {
	for _, action := range []string{"close", "cancel_write", "on_close", "do_close"} {
		t.Run(action, func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
			opts.SetPingInterval(time.Hour)
			s := NewServer(opts)
			t.Cleanup(func() { s.Close() })
			connected := make(chan Socket, 1)
			closed := make(chan struct{})
			var transportCloses atomic.Int32
			var rawCloses atomic.Int32
			_ = s.Once("connection", func(args ...any) {
				socket := args[0].(Socket)
				_ = socket.Once("close", func(...any) { close(closed) })
				_ = socket.Transport().On("close", func(...any) { transportCloses.Add(1) })
				_ = socket.Request().WebTransport.Load().On("close", func(...any) { rawCloses.Add(1) })
				connected <- socket
			})
			peer := readinessWebTransport(t, s)
			readinessWrite(t, peer, "0")
			_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, data, err := peer.ReadMessage(); err != nil || !bytes.HasPrefix(data, []byte(`0{"`)) {
				t.Fatalf("OPEN=%q error=%v", data, err)
			}
			var socket Socket
			select {
			case socket = <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("WebTransport connection was not published")
			}

			// Peer FIN/reset and either server close entry must release the
			// underlying session without emitting recursive raw close events.
			switch action {
			case "cancel_write":
				peer.stream.CancelWrite(0)
			case "on_close":
				socket.Transport().OnClose()
			case "do_close":
				socket.Transport().Close()
			default:
				if err := peer.stream.Close(); err != nil {
					t.Fatal(err)
				}
			}
			readinessWait(t, closed, "Engine close after peer stream shutdown")
			select {
			case <-peer.session.Context().Done():
			case <-time.After(time.Second):
				t.Fatal("Engine socket closed but its WebTransport session remains open")
			}
			if socket.ReadyState() != "closed" || transportCloses.Load() != 1 {
				t.Fatalf("state=%s transport close events=%d", socket.ReadyState(), transportCloses.Load())
			}
			// The peer can observe session closure before the server finishes
			// dispatching its raw event. Allow the close stack to unwind.
			time.Sleep(20 * time.Millisecond)
			wantRaw := int32(1)
			if action == "on_close" {
				// A transport close notification does not synthesize a raw event.
				wantRaw = 0
			}
			if got := rawCloses.Load(); got != wantRaw {
				t.Fatalf("raw close events=%d, want %d", got, wantRaw)
			}
		})
	}
}
