package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestWebSocketWaitsForAsyncMiddleware(t *testing.T) {
	for _, reject := range []bool{false, true} {
		name := "accept"
		if reject {
			name = "reject"
		}
		t.Run(name, func(t *testing.T) {
			s := NewServer(nil)
			defer s.Close()
			entered, resume, continued := make(chan struct{}), make(chan struct{}), make(chan struct{})
			s.Use(func(_ *types.HttpContext, next func(error)) {
				close(entered)
				go func() {
					<-resume
					if reject {
						next(errors.New("rejected asynchronously"))
					} else {
						next(nil)
					}
					close(continued)
				}()
			})
			returned := make(chan struct{})
			network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s.ServeHTTP(w, r)
				close(returned)
			}))
			defer network.Close()
			type result struct {
				connection *websocket.Conn
				response   *http.Response
				err        error
			}
			dialed := make(chan result, 1)
			go func() {
				connection, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
				dialed <- result{connection, response, err}
			}()
			readinessWait(t, entered, "asynchronous middleware")
			select {
			case <-returned:
				t.Error("upgrade handler returned before middleware completed")
			case <-time.After(20 * time.Millisecond):
			}
			close(resume)
			readinessWait(t, continued, "middleware continuation")
			readinessWait(t, returned, "upgrade handler completion")
			select {
			case got := <-dialed:
				if got.connection != nil {
					defer func() { _ = got.connection.Close() }()
				}
				if got.response != nil {
					defer func() { _ = got.response.Body.Close() }()
				}
				if reject {
					if got.err == nil || got.response == nil || got.response.StatusCode != http.StatusBadRequest {
						t.Fatalf("rejection response=%v error=%v", got.response, got.err)
					}
				} else if got.err != nil {
					t.Fatalf("valid websocket rejected: response=%v error=%v", got.response, got.err)
				} else {
					_ = got.connection.SetReadDeadline(time.Now().Add(time.Second))
					if _, body, err := got.connection.ReadMessage(); err != nil || len(body) == 0 || body[0] != '0' {
						t.Fatalf("OPEN=%q error=%v", body, err)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("websocket dial did not finish")
			}
		})
	}
}

func TestUpgradeAbandonedMiddlewareReleasesHandler(t *testing.T) {
	for _, finish := range []string{"cancel", "response"} {
		t.Run(finish, func(t *testing.T) {
			var authenticated atomic.Int32
			opts := config.DefaultServerOptions()
			opts.SetAllowRequest(func(*types.HttpContext) error { authenticated.Add(1); return nil })
			s := NewServer(opts)
			defer s.Close()
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=websocket", nil).WithContext(parent))
			defer ctx.Flush()
			nextReady := make(chan func(error), 1)
			s.Use(func(_ *types.HttpContext, next func(error)) { nextReady <- next })
			returned := make(chan struct{})
			go func() { s.HandleUpgrade(ctx); close(returned) }()
			next := <-nextReady
			if finish == "cancel" {
				cancel()
			} else {
				_, _ = ctx.Write([]byte("handled by middleware"))
			}
			readinessWait(t, returned, "abandoned upgrade")
			// A delayed next after finalization must not run authentication or I/O.
			next(nil)
			if authenticated.Load() != 0 {
				t.Fatal("late middleware continuation ran authentication")
			}
		})
	}
}

func TestUpgradeMiddlewareContinuationRunsOnce(t *testing.T) {
	var authenticated atomic.Int32
	opts := config.DefaultServerOptions()
	opts.SetAllowRequest(func(*types.HttpContext) error { authenticated.Add(1); return nil })
	s := NewServer(opts)
	defer s.Close()
	s.Use(func(_ *types.HttpContext, next func(error)) { next(nil); next(nil) })
	network := httptest.NewServer(s)
	defer network.Close()
	connection, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err = connection.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if authenticated.Load() != 1 {
		t.Fatalf("authentication ran %d times for one upgrade", authenticated.Load())
	}
}

func TestUpgradeCancellationWaitsForActiveContinuation(t *testing.T) {
	entered, resume := make(chan struct{}), make(chan struct{})
	opts := config.DefaultServerOptions()
	opts.SetAllowRequest(func(*types.HttpContext) error {
		close(entered)
		<-resume
		return nil
	})
	s := NewServer(opts)
	defer s.Close()
	s.Use(func(_ *types.HttpContext, next func(error)) { go next(nil) })
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=websocket", nil).WithContext(parent))
	defer ctx.Flush()
	returned := make(chan struct{})
	go func() { s.HandleUpgrade(ctx); close(returned) }()
	readinessWait(t, entered, "active upgrade verification")
	cancel()
	readinessWait(t, ctx.Done(), "request cancellation")
	select {
	case <-returned:
		t.Error("handler returned while its continuation was still using the request")
	case <-time.After(20 * time.Millisecond):
	}
	close(resume)
	readinessWait(t, returned, "canceled continuation completion")
}
