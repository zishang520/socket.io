package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type closedHandshakeResult struct {
	ctx       *types.HttpContext
	code      *types.CodeMessage
	transport transports.Transport
}

type closedHandshakeServer struct {
	Server
	result chan closedHandshakeResult
}

func (s *closedHandshakeServer) Handshake(name string, ctx *types.HttpContext) (*types.CodeMessage, transports.Transport) {
	code, transport := s.Server.Handshake(name, ctx)
	s.result <- closedHandshakeResult{ctx: ctx, code: code, transport: transport}
	return code, transport
}

type blockedHandshakeWriter struct {
	http.ResponseWriter
	entered chan struct{}
	resume  <-chan struct{}
}

func (w *blockedHandshakeWriter) WriteHeader(code int) {
	close(w.entered)
	<-w.resume
	w.ResponseWriter.WriteHeader(code)
}

func TestClosedPollingHandshakeRetainsResponseOwnership(t *testing.T) {
	for _, test := range []struct {
		name, stage string
		http2       bool
	}{
		{"HTTP1/headers", "headers", false},
		{"HTTP1/write", "write", false},
		{"HTTP2/headers", "headers", true},
		{"HTTP2/write", "write", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			entered, resume, handled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			server := &closedHandshakeServer{Server: MakeServer(), result: make(chan closedHandshakeResult, 1)}
			server.Prototype(server)
			server.Construct(nil)
			t.Cleanup(func() { server.Close() })
			if test.stage == "headers" {
				_ = server.On("headers", func(...any) { close(entered); <-resume })
			}
			// Closing from a public drain callback rejects the Socket after the
			// transport accepted OPEN but before its HTTP response has finished.
			_ = server.On("drain", func(args ...any) {
				<-entered
				args[0].(Socket).Close(true)
			})
			network := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handled)
				if test.stage == "write" {
					w = &blockedHandshakeWriter{ResponseWriter: w, entered: entered, resume: resume}
				}
				server.ServeHTTP(w, r)
			}))
			network.EnableHTTP2 = test.http2
			if test.http2 {
				network.StartTLS()
			} else {
				network.Start()
			}
			t.Cleanup(network.Close)
			clientDone := make(chan struct{})
			var response *http.Response
			var body []byte
			var requestErr error
			go func() {
				defer close(clientDone)
				response, requestErr = network.Client().Get(network.URL + "/?EIO=4&transport=polling")
				if requestErr != nil {
					return
				}
				defer func() { _ = response.Body.Close() }()
				body, requestErr = io.ReadAll(response.Body)
			}()
			var outcome closedHandshakeResult
			select {
			case outcome = <-server.result:
			case <-time.After(2 * time.Second):
				t.Fatal("handshake did not return while its response was pending")
			}
			if outcome.code != BAD_REQUEST || outcome.transport == nil {
				t.Errorf("rejected handshake=(%v, %v), want BAD_REQUEST/transport", outcome.code, outcome.transport)
			}
			if server.ClientsCount() != 0 {
				t.Error("closed handshake published a Socket")
			}
			if outcome.ctx.ResponseCommitted() != (test.stage == "write") {
				t.Error("wrong response commitment while its owner is paused")
			}
			select {
			case <-outcome.ctx.Done():
				t.Error("pending response finalized before its owner finished")
			default:
			}
			drained := make(chan struct{})
			if outcome.transport != nil {
				_ = outcome.transport.Once("drain", func(...any) { close(drained) })
			}
			release()
			readinessWait(t, clientDone, "HTTP client completion")
			readinessWait(t, handled, "HTTP handler completion")
			readinessWait(t, outcome.ctx.Done(), "HTTP context completion")
			if requestErr != nil {
				t.Fatal(requestErr)
			}
			if (response.ProtoMajor == 2) != test.http2 {
				t.Fatalf("unexpected HTTP protocol: %s", response.Proto)
			}
			if response.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "0{") {
				t.Errorf("polling response=(%d, %q), want 200/OPEN", response.StatusCode, body)
			}
			if got := response.Header.Get("Content-Type"); got != "text/plain; charset=UTF-8" {
				t.Errorf("OPEN Content-Type=%q, want text/plain; charset=UTF-8", got)
			}
			if outcome.transport != nil {
				readinessWait(t, drained, "queued response completion")
				if outcome.transport.ReadyState() != "closed" {
					t.Error("late write resurrected the transport")
				}
			}
		})
	}
}
