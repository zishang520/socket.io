package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go/http3"
	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
	wire "github.com/zishang520/socket.io/v3/pkg/webtransport"
)

// Build real stream transports without passing through the managed Handshake.
func standaloneSocketTransport(t *testing.T, name string, protocol int) (*types.HttpContext, transports.Transport, readinessConnection) {
	t.Helper()
	created := make(chan *types.HttpContext, 1)
	var peer readinessConnection
	if name == transports.WEBSOCKET {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upgrader := websocket.Upgrader{}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			ctx := types.NewHttpContext(w, r)
			ctx.Websocket.Store(&types.WebSocketConn{EventEmitter: types.NewEventEmitter(), Conn: conn})
			created <- ctx
		}))
		t.Cleanup(server.Close)
		conn, response, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws%s/?EIO=%d", strings.TrimPrefix(server.URL, "http"), protocol), nil)
		if response != nil {
			_ = response.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		peer = conn
	} else {
		server := &wt.Server{H3: &http3.Server{}}
		server.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			session, err := server.Upgrade(w, r)
			if err != nil {
				t.Error(err)
				return
			}
			stream, err := session.AcceptStream(r.Context())
			if err != nil {
				t.Error(err)
				return
			}
			ctx := types.NewHttpContext(w, r)
			ctx.WebTransport.Store(&types.WebTransportConn{
				EventEmitter: types.NewEventEmitter(),
				Conn:         wire.NewConn(session, stream, true, 0, 0, nil, nil, nil),
			})
			created <- ctx
		})
		address, dialer := readinessWebTransportServer(t, server)
		deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, session, err := dialer.Dial(deadline, address+"/?EIO=4", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.CloseWithError(0, "") })
		stream, err := session.OpenStreamSync(deadline)
		if err != nil {
			t.Fatal(err)
		}
		peer = wire.NewConn(session, stream, false, 0, 0, nil, nil, nil)
		// Expose the stream to AcceptStream without generating a heartbeat.
		readinessWrite(t, peer, "6")
	}

	select {
	case ctx := <-created:
		t.Cleanup(ctx.Flush)
		var transport transports.Transport
		if name == transports.WEBSOCKET {
			transport = transports.NewWebSocket(ctx)
		} else {
			transport = transports.NewWebTransport(ctx)
		}
		t.Cleanup(func() { transport.Close() })
		return ctx, transport, peer
	case <-time.After(5 * time.Second):
		t.Fatal("standalone stream was not accepted")
		return nil, nil, nil
	}
}

func TestStandaloneSocketStreamHeartbeatRequiresInit(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		protocol int
	}{
		{transports.WEBSOCKET, 3},
		{transports.WEBSOCKET, 4},
		{transports.WEBTRANSPORT, 4},
	} {
		for _, constructor := range []string{"NewSocket", "MakeSocket.Construct"} {
			t.Run(fmt.Sprintf("%s/EIO%d/%s", scenario.name, scenario.protocol, constructor), func(t *testing.T) {
				opts := config.DefaultServerOptions()
				opts.SetAllowEIO3(scenario.protocol == 3)
				opts.SetPingInterval(50 * time.Millisecond)
				opts.SetPingTimeout(200 * time.Millisecond)
				server := NewServer(opts)
				t.Cleanup(func() { server.Close() })
				ctx, transport, peer := standaloneSocketTransport(t, scenario.name, scenario.protocol)
				var conn Socket
				if constructor == "NewSocket" {
					conn = NewSocket("standalone", server, transport, ctx, scenario.protocol)
				} else {
					conn = MakeSocket()
					conn.Construct("standalone", server, transport, ctx, scenario.protocol)
				}
				t.Cleanup(func() { conn.Close(true) })
				implementation := conn.(*socket)
				if implementation.pingIntervalTimer.Load() != nil || implementation.pingTimeoutTimer.Load() != nil {
					t.Fatal("stream construction started heartbeat before Init")
				}
				heartbeat := make(chan struct{}, 1)
				closed := make(chan string, 1)
				var pings, closes atomic.Int32
				_ = conn.On("packetCreate", func(args ...any) {
					if args[0].(*packet.Packet).Type == packet.PING {
						pings.Add(1)
					}
				})
				_ = conn.Once("heartbeat", func(...any) { close(heartbeat) })
				_ = conn.On("close", func(args ...any) {
					if closes.Add(1) == 1 {
						closed <- args[0].(string)
					}
				})
				conn.Init()
				assertSocketInitIdempotent(t, conn)
				transport.Init()
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				if _, data, err := peer.ReadMessage(); err != nil || !strings.HasPrefix(string(data), "0{") {
					t.Fatalf("OPEN=%q, error=%v", data, err)
				}
				if scenario.protocol == 3 {
					readinessWrite(t, peer, "2")
					readinessRead(t, peer, "3")
				} else {
					readinessRead(t, peer, "2")
					readinessWrite(t, peer, "3")
				}
				readinessWait(t, heartbeat, "standalone heartbeat")
				if scenario.protocol != 3 {
					conn.Close(true)
				}
				select {
				case reason := <-closed:
					if scenario.protocol == 3 && reason != "ping timeout" {
						t.Fatalf("silent EIO3 peer closed with reason %q", reason)
					}
				case <-time.After(time.Second):
					t.Fatal("standalone socket did not close")
				}
				pingsAtClose := pings.Load()
				conn.Close(true)
				conn.Init()
				<-time.After(2 * opts.PingInterval())
				if conn.ReadyState() != "closed" || closes.Load() != 1 || pings.Load() != pingsAtClose {
					t.Fatal("closed socket emitted a late heartbeat or repeated close")
				}
			})
		}
	}
}
