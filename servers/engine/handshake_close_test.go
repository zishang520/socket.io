package engine

import (
	"errors"
	"net/http"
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

type failedHandshakeCloseServer struct {
	Server
	rawCloses       atomic.Int32
	mode            string
	rawClosed       chan struct{}
	transportClosed chan struct{}
}

func (s *failedHandshakeCloseServer) Handshake(name string, ctx *types.HttpContext) (*types.CodeMessage, transports.Transport) {
	var connection types.EventEmitter = ctx.Websocket.Load()
	if conn := ctx.WebTransport.Load(); conn != nil {
		connection = conn
	}
	_ = connection.On("close", func(...any) {
		if s.rawCloses.Add(1) == 1 {
			close(s.rawClosed)
		}
	})
	if s.mode == "handshake" {
		return FORBIDDEN, nil
	}
	return s.Server.Handshake(name, ctx)
}
func (s *failedHandshakeCloseServer) CreateTransport(name string, ctx *types.HttpContext) (transports.Transport, error) {
	transport, err := s.Server.CreateTransport(name, ctx)
	if err != nil {
		return nil, err
	}
	_ = transport.Once("close", func(...any) { close(s.transportClosed) })
	switch s.mode {
	case "timeout":
		<-s.rawClosed
	case "raw_close":
		if conn := ctx.WebTransport.Load(); conn != nil {
			_ = conn.CloseWithError(0, "")
		} else {
			_ = ctx.Websocket.Load().Close()
		}
	}
	return nil, errors.New("constructor failed after allocation")
}
func TestFailedHandshakeClosesRawConnectionOnce(t *testing.T) {
	for _, mode := range []string{"handshake", "constructor", "timeout", "raw_close"} {
		t.Run(mode, func(t *testing.T) {
			server := &failedHandshakeCloseServer{Server: MakeServer(), mode: mode, rawClosed: make(chan struct{}), transportClosed: make(chan struct{})}
			server.Prototype(server)
			opts := config.DefaultServerOptions()
			if mode == "timeout" {
				opts.SetUpgradeTimeout(20 * time.Millisecond)
			}
			server.Construct(opts)
			handled := make(chan struct{})
			network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { defer close(handled); server.ServeHTTP(w, r) }))
			defer network.Close()
			defer server.Close()
			peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = peer.Close() }()
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			_, _, _ = peer.ReadMessage()
			select {
			case <-handled:
			case <-time.After(time.Second):
				t.Fatal("handler retained")
			}
			if mode != "handshake" {
				select {
				case <-server.transportClosed:
				case <-time.After(time.Second):
					t.Fatal("transport retained")
				}
			}
			t.Logf("rawCloses=%d clients=%d", server.rawCloses.Load(), server.ClientsCount())
			if got := server.rawCloses.Load(); got != 1 {
				t.Fatalf("failed handshake emitted %d raw close events, want 1", got)
			}
		})
	}
}

func TestFailedWebTransportHandshakeClosesRawConnectionOnce(t *testing.T) {
	for _, mode := range []string{"handshake", "constructor", "timeout", "raw_close"} {
		t.Run(mode, func(t *testing.T) {
			server := &failedHandshakeCloseServer{Server: MakeServer(), mode: mode, rawClosed: make(chan struct{}), transportClosed: make(chan struct{})}
			server.Prototype(server)
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
			if mode == "timeout" {
				opts.SetUpgradeTimeout(100 * time.Millisecond)
			}
			server.Construct(opts)
			t.Cleanup(func() { server.Close() })
			peer := readinessWebTransport(t, server)
			readinessWrite(t, peer, "0")
			readinessWait(t, peer.handlerDone, "failed WebTransport handshake handler")
			readinessWait(t, peer.session.Context().Done(), "failed WebTransport session close")
			if mode != "handshake" {
				readinessWait(t, server.transportClosed, "failed WebTransport cleanup")
			}
			if count := server.rawCloses.Load(); count != 1 || server.ClientsCount() != 0 {
				t.Fatalf("rawCloses=%d clients=%d", count, server.ClientsCount())
			}
		})
	}
}
