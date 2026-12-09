package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type pollingCloseBarrier struct {
	stage   string
	entered chan struct{}
	resume  <-chan struct{}
}

func (b *pollingCloseBarrier) wait(ctx *types.HttpContext, stage string) {
	if b.stage == stage && ctx.Method() == http.MethodGet && ctx.Query().Peek("sid") != "" {
		close(b.entered)
		<-b.resume
	}
}

type pollingCloseServer struct {
	Server
	barrier *pollingCloseBarrier
}

func (s *pollingCloseServer) Verify(ctx *types.HttpContext, upgrade bool) (*types.CodeMessage, map[string]any) {
	code, detail := s.Server.Verify(ctx, upgrade)
	if code == nil && !upgrade {
		s.barrier.wait(ctx, "verified")
	}
	return code, detail
}

type pollingCloseTransport struct {
	transports.Polling
	barrier *pollingCloseBarrier
}

func (p *pollingCloseTransport) OnRequest(ctx *types.HttpContext) {
	p.barrier.wait(ctx, "dispatched")
	p.Polling.OnRequest(ctx)
}

type pollingCloseBuilder struct {
	transports.PollingBuilder
	barrier *pollingCloseBarrier
}

func (b *pollingCloseBuilder) New(ctx *types.HttpContext) transports.Transport {
	p := &pollingCloseTransport{Polling: transports.MakePolling(), barrier: b.barrier}
	p.Prototype(p)
	p.Construct(ctx)
	return p
}

func TestPollingCloseRequestOrdering(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		for _, stage := range []string{"registered", "verified", "dispatched", "after_close"} {
			t.Run(fmt.Sprintf("EIO%d/%s", protocol, stage), func(t *testing.T) {
				entered, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				barrier := &pollingCloseBarrier{stage: stage, entered: entered, resume: resume}
				opts := config.DefaultServerOptions()
				opts.SetAllowEIO3(true)
				opts.SetPingInterval(time.Hour)
				opts.SetPingTimeout(time.Hour)
				opts.SetTransports(types.NewSet[transports.TransportCtor](&pollingCloseBuilder{barrier: barrier}))
				server := &pollingCloseServer{Server: MakeServer(), barrier: barrier}
				server.Prototype(server)
				server.Construct(opts)
				registered, closed := make(chan struct{}, 1), make(chan struct{})
				connected := make(chan Socket, 1)
				var transportErrors atomic.Int32
				_ = server.Once("connection", func(args ...any) {
					socket := args[0].(Socket)
					_ = socket.Transport().On("ready", func(...any) { registered <- struct{}{} })
					_ = socket.Transport().On("error", func(...any) { transportErrors.Add(1) })
					_ = socket.Once("close", func(...any) { close(closed) })
					connected <- socket
				})
				network := httptest.NewServer(server)
				defer func() {
					release()
					server.Close()
					network.Close()
				}()
				client := network.Client()
				client.Timeout = 2 * time.Second
				defer client.CloseIdleConnections()
				endpoint := network.URL + fmt.Sprintf("/engine.io/?EIO=%d&transport=polling&b64=1", protocol)
				handshake, _ := http.NewRequest(http.MethodGet, endpoint, nil)
				if response := readPollingResponse(client, handshake); response.err != nil || response.status != http.StatusOK {
					t.Fatalf("handshake = %+v", response)
				}
				select {
				case socket := <-connected:
					endpoint += "&sid=" + socket.Id()
				case <-time.After(time.Second):
					t.Fatal("handshake did not register a session")
				}
				pending := make(chan pollingHTTPResult, 1)
				get, _ := http.NewRequest(http.MethodGet, endpoint, nil)
				if stage != "after_close" {
					go func() { pending <- readPollingResponse(client, get) }()
					if stage == "registered" {
						readinessWait(t, registered, "pending GET registration")
					} else {
						readinessWait(t, entered, "GET admission barrier")
					}
				}
				closePayload, noopPayload := "1", "6"
				if protocol == 3 {
					closePayload, noopPayload = "1:1", "1:6"
				}
				post, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(closePayload))
				post.Header.Set("Content-Type", "text/plain")
				if response := readPollingResponse(client, post); response.err != nil || response.status != http.StatusOK || response.body != "ok" {
					t.Fatalf("POST CLOSE = %+v", response)
				}
				readinessWait(t, closed, "POST closing the session")
				if stage == "after_close" {
					pending <- readPollingResponse(client, get)
				} else {
					release()
				}
				response := <-pending
				if stage == "registered" {
					if response.err != nil || response.status != http.StatusOK || response.body != noopPayload {
						t.Fatalf("pending GET = %+v, want 200 with %q", response, noopPayload)
					}
				} else if response.err != nil || response.status != http.StatusBadRequest {
					// Verification and dispatch do not reserve a pending poll.
					// Once close wins registration, the request must be rejected.
					t.Fatalf("GET after session close = %+v, want 400", response)
				}
				if got := transportErrors.Load(); got != 0 {
					t.Fatalf("closed session rejection emitted %d transport errors", got)
				}
			})
		}
	}
}
