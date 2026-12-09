package transports

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/types"
	wire "github.com/zishang520/socket.io/v3/pkg/webtransport"
)

type streamInitPeer interface {
	WriteMessage(int, []byte) error
	ReadMessage() (int, []byte, error)
	SetReadDeadline(time.Time) error
}

func newStreamInitPeer(t *testing.T, name string) (Transport, streamInitPeer) {
	t.Helper()
	created := make(chan Transport, 1)
	if name == WEBSOCKET {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upgrader := ws.Upgrader{}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			ctx := types.NewHttpContext(w, r)
			ctx.Websocket.Store(&types.WebSocketConn{EventEmitter: types.NewEventEmitter(), Conn: conn})
			t.Cleanup(ctx.Flush)
			created <- NewWebSocket(ctx)
		}))
		t.Cleanup(server.Close)
		peer, response, err := ws.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/?EIO=4", nil)
		if response != nil {
			_ = response.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = peer.Close() })
		select {
		case transport := <-created:
			t.Cleanup(transport.OnClose)
			return transport, peer
		case <-time.After(5 * time.Second):
			t.Fatal("WebSocket transport was not constructed")
		}
	}

	certificateServer := httptest.NewTLSServer(nil)
	certificate := certificateServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certificateServer.Certificate())
	certificateServer.Close()
	udp, listenErr := net.ListenPacket("udp", "127.0.0.1:0")
	if listenErr != nil {
		t.Fatal(listenErr)
	}
	server := &wt.Server{H3: &http3.Server{TLSConfig: &tls.Config{
		Certificates: []tls.Certificate{certificate}, NextProtos: []string{http3.NextProtoH3},
	}}}
	server.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, err := server.Upgrade(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		stream, err := session.AcceptStream(t.Context())
		if err != nil {
			t.Error(err)
			return
		}
		ctx := types.NewHttpContext(w, r)
		ctx.WebTransport.Store(&types.WebTransportConn{
			EventEmitter: types.NewEventEmitter(),
			Conn:         wire.NewConn(session, stream, false, 0, 0, nil, nil, nil),
		})
		t.Cleanup(ctx.Flush)
		created <- NewWebTransport(ctx)
	})
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = server.Serve(udp) }()
	t.Cleanup(func() { _ = server.Close(); _ = udp.Close(); <-stopped })
	clientUDP, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	clientQUIC := &quic.Transport{Conn: clientUDP}
	dialer := &wt.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialAddr: func(ctx context.Context, address string, tlsConfig *tls.Config, config *quic.Config) (*quic.Conn, error) {
			peer, resolveErr := net.ResolveUDPAddr("udp", address)
			if resolveErr != nil {
				return nil, resolveErr
			}
			return clientQUIC.DialEarly(ctx, peer, tlsConfig, config)
		},
	}
	t.Cleanup(func() { _ = dialer.Close(); _ = clientQUIC.Close(); _ = clientUDP.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, session, err := dialer.Dial(ctx, "https://"+udp.LocalAddr().String()+"/?EIO=4", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.CloseWithError(0, "") })
	stream, err := session.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peer := wire.NewConn(session, stream, true, 0, 0, nil, nil, nil)
	// The first write exposes the bidirectional stream to AcceptStream. Leave
	// this NOOP buffered so construction never needs to read application data.
	if err := peer.WriteMessage(wire.TextMessage, []byte("6")); err != nil {
		t.Fatal(err)
	}
	select {
	case transport := <-created:
		t.Cleanup(transport.OnClose)
		return transport, peer
	case <-time.After(5 * time.Second):
		t.Fatal("WebTransport was not constructed")
	}
	return nil, nil
}

func TestStreamTransportRequiresExplicitInit(t *testing.T) {
	for _, name := range []string{WEBSOCKET, WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			transport, peer := newStreamInitPeer(t, name)
			messages := make(chan string, 4)
			_ = transport.On("packet", func(args ...any) {
				p := args[0].(*packet.Packet)
				if p.Type == packet.MESSAGE {
					data, err := io.ReadAll(p.Data)
					if err != nil {
						t.Error(err)
					}
					messages <- string(data)
				}
			})
			if err := peer.WriteMessage(ws.TextMessage, []byte("4first")); err != nil {
				t.Fatal(err)
			}
			select {
			case value := <-messages:
				t.Fatalf("constructor read %q before Init", value)
			case <-time.After(25 * time.Millisecond):
			}
			// Opening transports may start a reader while awaiting their backend.
			transport.SetReadyState("opening")
			var initWorkers sync.WaitGroup
			for range 16 {
				initWorkers.Go(transport.Init)
			}
			initWorkers.Wait()
			if err := peer.WriteMessage(ws.TextMessage, []byte("4second")); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"first", "second"} {
				select {
				case got := <-messages:
					if got != want {
						t.Fatalf("message=%q, want %q", got, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("Init did not deliver %q", want)
				}
			}
		})
	}
}

func TestStreamTransportInitAfterClose(t *testing.T) {
	for _, name := range []string{WEBSOCKET, WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			transport, peer := newStreamInitPeer(t, name)
			var closes, packets atomic.Int32
			_ = transport.On("close", func(...any) { closes.Add(1) })
			_ = transport.On("packet", func(...any) { packets.Add(1) })
			transport.Close()
			transport.Init()
			transport.Init()
			_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, err := peer.ReadMessage()
			var timeout net.Error
			if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
				t.Fatalf("Close did not release the peer: %v", err)
			}
			if transport.ReadyState() != "closed" || closes.Load() != 1 || packets.Load() != 0 {
				t.Fatalf("state=%s close=%d packets=%d", transport.ReadyState(), closes.Load(), packets.Load())
			}
		})
	}
}

func TestStreamTransportInitDuringCloseCallback(t *testing.T) {
	for _, name := range []string{WEBSOCKET, WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			transport, peer := newStreamInitPeer(t, name)
			packets := make(chan struct{}, 4)
			_ = transport.On("packet", func(...any) { packets <- struct{}{} })
			entered, resume, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(release)
			go func() {
				transport.Close(func() { close(entered); <-resume })
				close(closed)
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not invoke its callback")
			}
			transport.Init()
			if err := peer.WriteMessage(ws.TextMessage, []byte("4late")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-packets:
				t.Fatal("Init began reading while transport was closing")
			case <-time.After(25 * time.Millisecond):
			}
			release()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not finish after its callback returned")
			}
		})
	}
}

func TestStreamTransportInitRacesClose(t *testing.T) {
	for _, name := range []string{WEBSOCKET, WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			transport, peer := newStreamInitPeer(t, name)
			var closes atomic.Int32
			_ = transport.On("close", func(...any) { closes.Add(1) })
			start := make(chan struct{})
			var workers sync.WaitGroup
			for range 16 {
				workers.Go(func() { <-start; transport.Init() })
			}
			workers.Go(func() { <-start; transport.Close() })
			close(start)
			workers.Wait()
			_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, err := peer.ReadMessage()
			var timeout net.Error
			if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
				t.Fatalf("concurrent Close did not release the peer: %v", err)
			}
			if transport.ReadyState() != "closed" || closes.Load() != 1 {
				t.Fatalf("state=%s close=%d", transport.ReadyState(), closes.Load())
			}
		})
	}
}
