package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
	webtrans "github.com/zishang520/socket.io/v3/pkg/webtransport"
)

type webTransportMiddlewareServer struct {
	Server
	middlewareCalls atomic.Int32
}

func (s *webTransportMiddlewareServer) ApplyMiddlewares(ctx *types.HttpContext, next func(error)) {
	s.middlewareCalls.Add(1)
	s.Server.ApplyMiddlewares(ctx, next)
}

func TestWebTransportMiddlewareRejection(t *testing.T) {
	opts := config.DefaultServerOptions()
	opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
	var authenticated, originChecks atomic.Int32
	opts.SetAllowRequest(func(*types.HttpContext) error { authenticated.Add(1); return nil })
	server := &webTransportMiddlewareServer{Server: MakeServer()}
	server.Prototype(server)
	server.Construct(opts)
	t.Cleanup(func() { server.Close() })
	server.Use(func(_ *types.HttpContext, next func(error)) { next(errors.New("not authorized")) })
	webServer := &wt.Server{
		H3:          &http3.Server{},
		CheckOrigin: func(*http.Request) bool { originChecks.Add(1); return true },
	}
	webServer.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.OnWebTransportSession(types.NewHttpContext(w, r), webServer)
	})
	baseURL, dialer := readinessWebTransportServer(t, webServer)
	webTransportCheckOriginHandshake(t, dialer, baseURL+"/engine.io/", "", http.StatusBadRequest)
	if server.middlewareCalls.Load() != 1 || authenticated.Load() != 0 || originChecks.Load() != 0 || server.ClientsCount() != 0 {
		t.Fatalf("rejected middleware stages: middleware=%d auth=%d origin=%d clients=%d", server.middlewareCalls.Load(), authenticated.Load(), originChecks.Load(), server.ClientsCount())
	}
}

func TestWebTransportCancellationDuringUpgradeClosesSession(t *testing.T) {
	type cancelKey struct{}
	opts := config.DefaultServerOptions()
	opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
	opts.SetUpgradeTimeout(time.Minute)
	server := NewServer(opts)
	t.Cleanup(func() { server.Close() })
	// Cancel after the Engine guard, while WT Upgrade owns the request. Its
	// session must still close when the following AcceptStream is canceled.
	webServer := &wt.Server{H3: &http3.Server{}, CheckOrigin: func(r *http.Request) bool {
		r.Context().Value(cancelKey{}).(context.CancelFunc)()
		return true
	}}
	returned := make(chan struct{})
	webServer.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		requestContext, cancel := context.WithCancel(r.Context())
		defer cancel()
		requestContext = context.WithValue(requestContext, cancelKey{}, cancel)
		server.OnWebTransportSession(types.NewHttpContext(w, r.WithContext(requestContext)), webServer)
	})
	baseURL, dialer := readinessWebTransportServer(t, webServer)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, session, err := dialer.Dial(ctx, baseURL+"/engine.io/", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.CloseWithError(0, "") }()
	readinessWait(t, returned, "canceled WT stream accept")
	readinessWait(t, session.Context().Done(), "canceled upgraded WT session")
	if server.ClientsCount() != 0 {
		t.Fatal("canceled WT upgrade published a socket")
	}
}

func TestWebTransportWaitsForAsyncMiddleware(t *testing.T) {
	for _, outcome := range []string{"accept", "reject", "middleware_response", "authorization_response"} {
		t.Run(outcome, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			continued, returned := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(release)
			var authenticated, originChecks atomic.Int32
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
			opts.SetAllowRequest(func(ctx *types.HttpContext) error {
				authenticated.Add(1)
				if outcome == "authorization_response" {
					_, _ = ctx.WriteResponse(http.StatusUnauthorized, []byte("handled by authorization"))
				}
				return nil
			})
			server := NewServer(opts)
			t.Cleanup(func() { server.Close() })
			server.Use(func(ctx *types.HttpContext, next func(error)) {
				close(entered)
				go func() {
					defer close(continued)
					<-resume
					switch outcome {
					case "reject":
						next(errors.New("rejected asynchronously"))
					case "middleware_response":
						_, _ = ctx.WriteResponse(http.StatusUnauthorized, []byte("handled by middleware"))
					default:
						ctx.ResponseHeaders().Set("X-Middleware", "ran")
						next(nil)
						next(nil) // A duplicate continuation cannot upgrade twice.
					}
				}()
			})
			webServer := &wt.Server{
				H3:          &http3.Server{},
				CheckOrigin: func(*http.Request) bool { originChecks.Add(1); return true },
			}
			webServer.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(returned)
				server.OnWebTransportSession(types.NewHttpContext(w, r), webServer)
			})
			baseURL, dialer := readinessWebTransportServer(t, webServer)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			type result struct {
				response *http.Response
				session  *wt.Session
				err      error
			}
			dialed := make(chan result, 1)
			go func() {
				response, session, err := dialer.Dial(ctx, baseURL+"/engine.io/", nil)
				dialed <- result{response, session, err}
			}()
			readinessWait(t, entered, "asynchronous WT middleware")
			select {
			case <-returned:
				t.Error("WT handler returned before asynchronous middleware completed")
			case <-time.After(20 * time.Millisecond):
			}
			release()
			var got result
			select {
			case got = <-dialed:
			case <-ctx.Done():
				t.Fatal("WT dial did not complete")
			}
			if got.session != nil {
				defer func() { _ = got.session.CloseWithError(0, "") }()
			}
			wantStatus, wantAuth, wantOrigin := http.StatusOK, int32(1), int32(1)
			switch outcome {
			case "reject":
				wantStatus, wantAuth, wantOrigin = http.StatusBadRequest, 0, 0
			case "middleware_response":
				wantStatus, wantAuth, wantOrigin = http.StatusUnauthorized, 0, 0
			case "authorization_response":
				wantStatus, wantOrigin = http.StatusUnauthorized, 0
			}
			if got.response == nil || got.response.StatusCode != wantStatus {
				t.Fatalf("WT response=%v error=%v, want %d", got.response, got.err, wantStatus)
			}
			if outcome == "accept" {
				if got.err != nil || got.session == nil {
					t.Fatalf("WT acceptance failed: %v", got.err)
				}
				if got.response.Header.Get("X-Middleware") != "ran" {
					t.Error("middleware response header was not sent")
				}
				stream, err := got.session.OpenStreamSync(ctx)
				if err != nil {
					t.Fatal(err)
				}
				peer := webtrans.NewConn(got.session, stream, false, 0, 0, nil, nil, nil)
				readinessWrite(t, peer, "0")
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				if _, body, err := peer.ReadMessage(); err != nil || !strings.HasPrefix(string(body), `0{"`) {
					t.Fatalf("OPEN=%q error=%v", body, err)
				}
			} else {
				_ = got.response.Body.Close()
				if got.err == nil || got.session != nil {
					t.Fatal("rejected request became a WT session")
				}
			}
			readinessWait(t, continued, "WT middleware completion")
			readinessWait(t, returned, "WT handler completion")
			if authenticated.Load() != wantAuth || originChecks.Load() != wantOrigin {
				t.Fatalf("auth=%d origin=%d, want %d/%d", authenticated.Load(), originChecks.Load(), wantAuth, wantOrigin)
			}
		})
	}
}

// Preserve the concrete HTTP/3 interfaces used by Upgrade while checking the
// same writer lifetime boundary as the HTTP/1 and HTTP/2 verification tests.
type middlewareHTTP3ResponseWriter struct {
	*verificationResponseWriter
	http3.Settingser
	http3.HTTPStreamer
	http.Flusher
}

func TestWebTransportMiddlewareCancellation(t *testing.T) {
	for _, phase := range []string{"pending", "authorization"} {
		t.Run(phase, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			continued, returned := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(release)
			var authenticated, originChecks atomic.Int32
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
			opts.SetAllowRequest(func(ctx *types.HttpContext) error {
				authenticated.Add(1)
				close(entered)
				<-resume
				ctx.ResponseHeaders().Set("X-Verified", "yes")
				return nil
			})
			server := NewServer(opts)
			t.Cleanup(func() { server.Close() })
			nextReady := make(chan func(error), 1)
			server.Use(func(_ *types.HttpContext, next func(error)) {
				if phase == "pending" {
					nextReady <- next
				} else {
					go func() { defer close(continued); next(nil) }()
				}
			})
			webServer := &wt.Server{H3: &http3.Server{}, CheckOrigin: func(*http.Request) bool { originChecks.Add(1); return true }}
			cancelReady := make(chan context.CancelFunc, 1)
			writers := make(chan *verificationResponseWriter, 1)
			webServer.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestContext, cancel := context.WithCancel(r.Context())
				defer cancel()
				defer close(returned)
				cancelReady <- cancel
				guard := &verificationResponseWriter{ResponseWriter: w, returned: returned}
				writers <- guard
				wrapped := &middlewareHTTP3ResponseWriter{guard, w.(http3.Settingser), w.(http3.HTTPStreamer), w.(http.Flusher)}
				server.OnWebTransportSession(types.NewHttpContext(wrapped, r.WithContext(requestContext)), webServer)
			})
			baseURL, dialer := readinessWebTransportServer(t, webServer)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			dialDone := make(chan struct{})
			go func() {
				defer close(dialDone)
				response, session, _ := dialer.Dial(ctx, baseURL+"/engine.io/", nil)
				if session != nil {
					_ = session.CloseWithError(0, "")
				} else if response != nil {
					_ = response.Body.Close()
				}
			}()
			var next func(error)
			if phase == "pending" {
				next = <-nextReady
			} else {
				readinessWait(t, entered, "WT authorization")
			}
			(<-cancelReady)()
			if phase == "authorization" {
				select {
				case <-returned:
					t.Error("HTTP/3 handler returned during active authorization")
				case <-time.After(20 * time.Millisecond):
				}
				release()
				readinessWait(t, continued, "canceled WT continuation")
			}
			readinessWait(t, returned, "canceled WT handler")
			if next != nil {
				next(nil)
			}
			readinessWait(t, dialDone, "canceled WT dial")
			wantAuth := int32(0)
			if phase == "authorization" {
				wantAuth = 1
			}
			if authenticated.Load() != wantAuth || originChecks.Load() != 0 || server.ClientsCount() != 0 || (<-writers).late.Load() {
				t.Fatalf("canceled WT request leaked beyond authorization: auth=%d origin=%d clients=%d", authenticated.Load(), originChecks.Load(), server.ClientsCount())
			}
		})
	}
}
