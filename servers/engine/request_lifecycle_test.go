package engine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

// Report late header access without touching a recycled HTTP/2 ResponseWriter.
type verificationResponseWriter struct {
	http.ResponseWriter
	returned <-chan struct{}
	late     atomic.Bool
}

func (w *verificationResponseWriter) Header() http.Header {
	select {
	case <-w.returned:
		w.late.Store(true)
		return make(http.Header)
	default:
		return w.ResponseWriter.Header()
	}
}

func TestHTTPRequestCancellationWaitsForActiveVerification(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		name := "HTTP1"
		if http2 {
			name = "HTTP2"
		}
		t.Run(name, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			continued, returned := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			opts := config.DefaultServerOptions()
			opts.SetAllowRequest(func(ctx *types.HttpContext) error {
				close(entered)
				<-resume
				ctx.ResponseHeaders().Set("X-Verified", "yes")
				return nil
			})
			server := NewServer(opts)
			server.Use(func(_ *types.HttpContext, next func(error)) {
				go func() { defer close(continued); next(nil) }()
			})
			cancelReady := make(chan context.CancelFunc, 1)
			writers := make(chan *verificationResponseWriter, 1)
			network := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestContext, cancel := context.WithCancel(r.Context())
				defer cancel()
				defer close(returned)
				cancelReady <- cancel
				guard := &verificationResponseWriter{ResponseWriter: w, returned: returned}
				writers <- guard
				server.ServeHTTP(guard, r.WithContext(requestContext))
			}))
			network.EnableHTTP2 = http2
			network.StartTLS()
			t.Cleanup(func() { release(); server.Close(); network.Close() })
			client := network.Client()
			client.Timeout = 2 * time.Second
			clientDone := make(chan struct{})
			go func() {
				defer close(clientDone)
				response, err := client.Get(network.URL + "/?EIO=4&transport=polling")
				if err == nil {
					_, _ = io.Copy(io.Discard, response.Body)
					_ = response.Body.Close()
				}
			}()
			readinessWait(t, entered, "active AllowRequest")
			(<-cancelReady)()
			select {
			case <-returned:
				t.Error("HTTP handler returned before active AllowRequest finished")
			case <-time.After(30 * time.Millisecond):
			}
			release()
			readinessWait(t, continued, "AllowRequest continuation return")
			readinessWait(t, returned, "HTTP handler return")
			readinessWait(t, clientDone, "HTTP client completion")
			if (<-writers).late.Load() {
				t.Error("AllowRequest accessed ResponseWriter.Header after its handler returned")
			}
		})
	}
}

func TestHTTPRequestCancellationRetiresPendingMiddleware(t *testing.T) {
	var authenticated atomic.Int32
	opts := config.DefaultServerOptions()
	opts.SetAllowRequest(func(*types.HttpContext) error { authenticated.Add(1); return nil })
	server := NewServer(opts)
	defer server.Close()
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil).WithContext(parent))
	defer ctx.Flush()
	nextReady := make(chan func(error), 1)
	server.Use(func(_ *types.HttpContext, next func(error)) { nextReady <- next })
	returned := make(chan struct{})
	go func() { server.HandleRequest(ctx); close(returned) }()
	next := <-nextReady
	cancel()
	readinessWait(t, returned, "canceled request with pending middleware")
	next(nil)
	if authenticated.Load() != 0 {
		t.Fatal("retired middleware continuation ran authentication")
	}
}
