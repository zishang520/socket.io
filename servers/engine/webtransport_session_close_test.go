package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
	wire "github.com/zishang520/socket.io/v3/pkg/webtransport"
)

func sessionClosePeer(t *testing.T, server Server) *readinessWebTransportConnection {
	t.Helper()
	webServer := &wt.Server{H3: &http3.Server{}}
	webServer.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.OnWebTransportSession(types.NewHttpContext(w, r), webServer)
	})
	baseURL, dialer := readinessWebTransportServer(t, webServer)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tlsConfig := dialer.TLSClientConfig.Clone()
	tlsConfig.NextProtos = []string{http3.NextProtoH3}
	conn, err := dialer.DialAddr(ctx, strings.TrimPrefix(baseURL, "https://"), tlsConfig, &quic.Config{
		EnableDatagrams: true, EnableStreamResetPartialDelivery: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseWithError(0, "") })
	// Transport.Dial closes QUIC as soon as the local session ends. Keep
	// ownership here until the peer receives the actual session close capsule.
	client, err := dialer.NewClientConn(conn)
	if err != nil {
		t.Fatal(err)
	}
	_, session, err := client.Dial(ctx, baseURL+"/engine.io/", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.CloseWithError(0, "") })
	stream, err := session.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return &readinessWebTransportConnection{
		Conn: wire.NewConn(session, stream, false, 0, 0, nil, nil, nil), session: session, stream: stream,
	}
}

func TestWebTransportPeerSessionCloseClassification(t *testing.T) {
	for _, code := range []wt.SessionErrorCode{0, 37} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet(WebTransport))
			opts.SetPingInterval(time.Hour)
			server := NewServer(opts)
			t.Cleanup(func() { server.Close() })
			connected := make(chan Socket, 1)
			closed := make(chan string, 1)
			transportClosed := make(chan struct{})
			transportErrors := make(chan error, 1)
			_ = server.Once("connection", func(args ...any) {
				peer := args[0].(Socket)
				_ = peer.Once("close", func(args ...any) { closed <- args[0].(string) })
				_ = peer.Transport().Once("close", func(...any) { close(transportClosed) })
				_ = peer.Transport().On("error", func(args ...any) { transportErrors <- args[0].(error) })
				connected <- peer
			})
			peer := sessionClosePeer(t, server)
			readinessWrite(t, peer, "0")
			_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, data, err := peer.ReadMessage(); err != nil || !bytes.HasPrefix(data, []byte(`0{"`)) {
				t.Fatalf("OPEN=%q error=%v", data, err)
			}
			var socket Socket
			select {
			case socket = <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("WebTransport session was not published")
			}
			if err := peer.session.CloseWithError(code, "peer ended session"); err != nil {
				t.Fatal(err)
			}
			wantReason := "transport close"
			if code != 0 {
				wantReason = "transport error"
			}
			select {
			case reason := <-closed:
				if reason != wantReason {
					t.Fatalf("close reason=%q, want %q", reason, wantReason)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("session close did not close the Engine socket")
			}
			readinessWait(t, transportClosed, "transport close notification")
			if code != 0 {
				select {
				case err := <-transportErrors:
					detail, ok := errors.AsType[*wt.SessionError](err)
					if !ok || detail.ErrorCode != code || !detail.Remote {
						t.Fatalf("transport error lost the session error: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("nonzero session error was hidden")
				}
			}
			select {
			case err := <-transportErrors:
				t.Fatalf("unexpected transport error: %v", err)
			default:
			}
			if socket.ReadyState() != "closed" || server.ClientsCount() != 0 {
				t.Fatalf("state=%s active=%d", socket.ReadyState(), server.ClientsCount())
			}
		})
	}
}
