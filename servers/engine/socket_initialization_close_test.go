package engine

import (
	"fmt"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestSocketGracefulCloseDuringOpen(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		t.Run(fmt.Sprintf("EIO%d", protocol), func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetPingInterval(20 * time.Millisecond)
			opts.SetPingTimeout(20 * time.Millisecond)
			ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest("GET", fmt.Sprintf("/?EIO=%d", protocol), nil))
			t.Cleanup(ctx.Flush)

			s := MakeSocket()
			t.Cleanup(func() { s.Close(true) })
			closed := make(chan any, 1)
			_ = s.Once("open", func(...any) { s.Close(false) })
			_ = s.Once("close", func(args ...any) { closed <- args[0] })

			// Without a pending GET, the buffered OPEN cannot drain.
			s.Construct("closing", NewServer(opts), transports.NewPolling(ctx), ctx, protocol)
			if s.ReadyState() == "open" {
				t.Fatal("open listener did not initiate graceful close")
			}
			select {
			case reason := <-closed:
				if reason != "ping timeout" {
					t.Fatalf("close reason = %v, want ping timeout", reason)
				}
			case <-time.After(time.Second):
				t.Fatalf("socket stuck in %q", s.ReadyState())
			}
		})
	}
}

func TestSocketForceCloseAfterTransportClosed(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		for _, state := range []string{"open", "closing"} {
			t.Run(fmt.Sprintf("EIO%d_%s", protocol, state), func(t *testing.T) {
				ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest("GET", fmt.Sprintf("/?EIO=%d", protocol), nil))
				t.Cleanup(ctx.Flush)
				server := NewServer(nil)
				t.Cleanup(func() { server.Close() })

				// Initialization can resume after its deadline closed the transport,
				// before Socket has had a chance to install a close listener.
				transport := transports.NewTransport(ctx)
				transport.OnClose()
				conn := NewSocket("late-initialization", server, transport, ctx, protocol)
				conn.SetReadyState(state)
				t.Cleanup(func() { conn.Close(true) })

				var closes atomic.Int32
				_ = conn.On("close", func(...any) {
					closes.Add(1)
					// A user close listener may close the same Socket again.
					conn.Close(true)
				})
				conn.Close(true)
				conn.Close(true)

				if got := conn.ReadyState(); got != "closed" {
					t.Fatalf("forced close left the Socket %q", got)
				}
				if got := closes.Load(); got != 1 {
					t.Fatalf("forced close emitted %d close events, want 1", got)
				}
				if !transport.Discarded() {
					t.Fatal("forced close did not discard the transport")
				}
				for _, event := range []types.EventName{"ready", "packet", "drain", "close"} {
					if got := transport.ListenerCount(event); got != 0 {
						t.Errorf("closed Socket retained %d transport %q listeners", got, event)
					}
				}

				// A late completion must not reactivate a canceled Socket. The
				// concrete value is inspected only to detect retained timer state;
				// all lifecycle actions above use the public Socket interface.
				implementation := conn.(*socket)
				conn.Init()
				if implementation.pingIntervalTimer.Load() != nil || implementation.pingTimeoutTimer.Load() != nil {
					t.Fatal("canceled initialization installed a heartbeat timer")
				}
				if got := len(implementation.writeBuffer); got != 0 {
					t.Fatalf("closed Socket retained %d buffered packets", got)
				}
			})
		}
	}
}

func TestSocketInitRacesClose(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		t.Run(fmt.Sprintf("EIO%d", protocol), func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetAllowEIO3(protocol == 3)
			opts.SetPingInterval(20 * time.Millisecond)
			opts.SetPingTimeout(20 * time.Millisecond)
			server := NewServer(opts)
			t.Cleanup(func() { server.Close() })
			ctx, transport, _ := standaloneSocketTransport(t, transports.WEBSOCKET, protocol)
			conn := NewSocket("init-close", server, transport, ctx, protocol)
			t.Cleanup(func() { conn.Close(true) })
			var closes, pings atomic.Int32
			_ = conn.On("close", func(...any) { closes.Add(1) })
			_ = conn.On("packetCreate", func(args ...any) {
				if args[0].(*packet.Packet).Type == packet.PING {
					pings.Add(1)
				}
			})
			start := make(chan struct{})
			var calls sync.WaitGroup
			for range 16 {
				calls.Go(func() { <-start; conn.Init() })
			}
			calls.Go(func() { <-start; conn.Close(true) })
			close(start)
			calls.Wait()
			implementation := conn.(*socket)
			interval, timeout := implementation.pingIntervalTimer.Load(), implementation.pingTimeoutTimer.Load()
			pingsAtClose := pings.Load()
			conn.Init()
			<-time.After(opts.PingInterval() + opts.PingTimeout())
			if conn.ReadyState() != "closed" || closes.Load() != 1 || pings.Load() != pingsAtClose {
				t.Fatal("Init reactivated a closing socket")
			}
			if implementation.pingIntervalTimer.Load() != interval || implementation.pingTimeoutTimer.Load() != timeout {
				t.Fatal("Init after close installed another timer")
			}
		})
	}
}
