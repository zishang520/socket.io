package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestWebSocketContextCloseObservesUpgradePublication(t *testing.T) {
	observerStarted, observerDone := make(chan struct{}), make(chan struct{})
	cancelRequest := make(chan context.CancelFunc, 1)
	var originCalls atomic.Int32
	opts := config.DefaultServerOptions()
	opts.SetIdleTimeout(time.Second)
	opts.SetCors(&types.Cors{Origin: func(string) bool {
		if originCalls.Add(1) == 2 {
			// The second check belongs to the WebSocket upgrader, after the
			// Engine request guard. Cancellation can overlap publication.
			(<-cancelRequest)()
			readinessWait(t, observerStarted, "HTTP close observer")
		}
		return true
	}})
	server := NewServer(opts)
	t.Cleanup(func() { server.Close() })
	contexts := make(chan *types.HttpContext, 1)
	server.Use(func(ctx *types.HttpContext, next func(error)) {
		_ = ctx.Once("close", func(...any) {
			defer close(observerDone)
			close(observerStarted)
			for range 1024 {
				runtime.KeepAlive(ctx.Websocket.Load())
				runtime.KeepAlive(ctx.IdleTimeout.Load())
				runtime.Gosched()
			}
		})
		contexts <- ctx
		next(nil)
	})
	handled := make(chan struct{})
	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handled)
		requestContext, cancel := context.WithCancel(r.Context())
		defer cancel()
		cancelRequest <- cancel
		server.ServeHTTP(w, r.WithContext(requestContext))
	}))
	t.Cleanup(network.Close)
	peer, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", http.Header{
		"Origin": {"https://example.com"},
	})
	if response != nil {
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	readinessWait(t, handled, "upgrade handler completion")
	readinessWait(t, observerDone, "HTTP close observer completion")
	ctx := <-contexts
	if originCalls.Load() != 2 || ctx.Context().Err() != context.Canceled {
		t.Fatal("request was not canceled during the WebSocket origin check")
	}
	if ctx.Websocket.Load() == nil || time.Duration(ctx.IdleTimeout.Load()) != time.Second {
		t.Fatal("upgrade did not publish the connection and idle timeout after cancellation")
	}
}

func newTransportReadTest(t *testing.T) (*types.HttpContext, *atomic.Int32) {
	t.Helper()
	contexts := make(chan *types.HttpContext, 1)
	closed := new(atomic.Int32)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		ctx := types.NewHttpContext(w, r)
		ctx.Websocket.Store(&types.WebSocketConn{EventEmitter: types.NewEventEmitter(), Conn: conn})
		_ = ctx.Websocket.Load().On("close", func(...any) { closed.Add(1) })
		contexts <- ctx
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	select {
	case ctx := <-contexts:
		return ctx, closed
	case <-time.After(2 * time.Second):
		t.Fatal("WebSocket upgrade did not complete")
		return nil, nil
	}
}

type readinessInitTransport struct {
	transports.Transport
	initCalls  atomic.Int32
	beforeInit func()
}

func (t *readinessInitTransport) Init() {
	t.initCalls.Add(1)
	if t.beforeInit != nil {
		t.beforeInit()
	}
	t.Transport.Init()
}

type readinessInitBuilder struct {
	transports.TransportCtor
}

func (b *readinessInitBuilder) New(ctx *types.HttpContext) transports.Transport {
	return &readinessInitTransport{Transport: b.TransportCtor.New(ctx)}
}

func TestTransportReadinessPollingNeedsNoBarrier(t *testing.T) {
	ctx := &types.HttpContext{}
	if !withTransportInitialization(ctx, 0, func(aborted func() bool) bool {
		return !aborted()
	}) {
		t.Fatal("polling unexpectedly requires stream initialization")
	}
}

func TestTransportInitWaitsForConnectionInitialization(t *testing.T) {
	for _, closeDuringInitialization := range []bool{false, true} {
		name := "success"
		if closeDuringInitialization {
			name = "closed"
		}
		t.Run(name, func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetTransports(types.NewSet[transports.TransportCtor](&readinessInitBuilder{TransportCtor: WebSocket}))
			opts.SetPingInterval(time.Hour)
			server := NewServer(opts)
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			connected := make(chan Socket, 1)
			initCalled := make(chan struct{}, 1)
			packets := make(chan struct{}, 1)
			_ = server.On("connection", func(args ...any) {
				conn := args[0].(Socket)
				transport := conn.Transport().(*readinessInitTransport)
				transport.beforeInit = func() {
					if conn.(*socket).pingIntervalTimer.Load() == nil {
						t.Error("transport Init ran before Socket heartbeat initialization")
					}
					if conn.Request().Websocket.Load().ListenerCount("close") != 1 {
						t.Error("transport Init ran before initialization subscription cleanup")
					}
					select {
					case initCalled <- struct{}{}:
					default:
					}
				}
				_ = conn.On("message", func(...any) { packets <- struct{}{} })
				connected <- conn
				<-resume
			})
			handled := make(chan struct{})
			network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handled)
				server.ServeHTTP(w, r)
			}))
			t.Cleanup(func() { release(); server.Close(); network.Close() })
			peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = peer.Close() })
			var conn Socket
			select {
			case conn = <-connected:
			case <-time.After(time.Second):
				t.Fatal("connection did not enter initialization")
			}
			transport := conn.Transport().(*readinessInitTransport)
			if transport.initCalls.Load() != 0 {
				t.Fatal("factory called Init before connection initialization")
			}
			readinessWrite(t, peer, "4queued-before-start")
			select {
			case <-packets:
				t.Fatal("packet delivered before connection initialization returned")
			case <-time.After(20 * time.Millisecond):
			}
			if closeDuringInitialization {
				conn.Close(true)
			}
			release()
			readinessWait(t, handled, "initialization completion")
			if closeDuringInitialization {
				if transport.initCalls.Load() != 0 {
					t.Fatal("closed initialization called transport Init")
				}
				select {
				case <-packets:
					t.Fatal("closed initialization delivered its buffered packet")
				default:
				}
			} else {
				readinessWait(t, initCalled, "transport Init")
				readinessWait(t, packets, "first packet after Init")
				if transport.initCalls.Load() != 1 {
					t.Fatalf("transport Init calls=%d, want 1", transport.initCalls.Load())
				}
			}
		})
	}
}

func TestTransportReadinessCompletion(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(map[bool]string{false: "failure", true: "success"}[success], func(t *testing.T) {
			ctx, closed := newTransportReadTest(t)
			if got := withTransportInitialization(ctx, 20*time.Millisecond, func(aborted func() bool) bool {
				if aborted() {
					t.Fatal("initialization started canceled")
				}
				return success
			}); got != success {
				t.Fatalf("initialization result = %v, want %v", got, success)
			}
			if got := ctx.Websocket.Load().ListenerCount("close"); got != 1 {
				t.Fatalf("initialization returned before removing its close listener: got %d", got)
			}
			// A completed scope must not retain its timeout or close subscription.
			time.Sleep(40 * time.Millisecond)
			if success && closed.Load() != 0 || !success && closed.Load() != 1 {
				t.Fatalf("success = %v, connection closes = %d", success, closed.Load())
			}
			if got := ctx.Websocket.Load().ListenerCount("close"); got != 1 {
				t.Fatalf("initialization retained a close subscription: got %d listeners", got)
			}
		})
	}
}

func TestTransportReadinessRawCloseCancelsWithoutRecursion(t *testing.T) {
	for _, action := range []string{"once", "repeated", "reentrant"} {
		t.Run(action, func(t *testing.T) {
			ctx, closed := newTransportReadTest(t)
			if action == "reentrant" {
				_ = ctx.Websocket.Load().Once("close", func(...any) { _ = ctx.Websocket.Load().Close() })
			}
			if withTransportInitialization(ctx, time.Hour, func(aborted func() bool) bool {
				_ = ctx.Websocket.Load().Close()
				if action == "repeated" {
					_ = ctx.Websocket.Load().Close()
				}
				if !aborted() {
					t.Fatal("raw close did not cancel initialization")
				}
				return true
			}) {
				t.Fatal("raw close was ignored")
			}
			abortUpgrade(ctx, BAD_REQUEST, nil)
			wantCloses := int32(2)
			if action == "once" {
				wantCloses = 1
			}
			if closed.Load() != wantCloses || ctx.Websocket.Load().ListenerCount("close") != 1 {
				t.Fatalf("close count=%d listeners=%d, want %d/1", closed.Load(), ctx.Websocket.Load().ListenerCount("close"), wantCloses)
			}
		})
	}
}

func TestTransportReadinessTimeoutDoesNotWaitForCloseListener(t *testing.T) {
	ctx, closes := newTransportReadTest(t)
	entered, blocked, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	t.Cleanup(release)
	_ = ctx.Websocket.Load().Once("close", func(...any) {
		close(entered)
		<-blocked
		close(finished)
	})
	if withTransportInitialization(ctx, 20*time.Millisecond, func(aborted func() bool) bool {
		readinessWait(t, entered, "blocking raw close callback")
		if !aborted() {
			t.Fatal("timeout did not cancel initialization before close returned")
		}
		return true
	}) {
		t.Fatal("timed-out initialization succeeded")
	}
	// The outer handshake must not close again while the timeout's close
	// callback is still running. It also must not wait for that callback.
	abortUpgrade(ctx, BAD_REQUEST, nil)
	if closes.Load() != 1 {
		t.Fatalf("timeout and rejection closed the connection %d times", closes.Load())
	}
	release()
	readinessWait(t, finished, "raw close completion")
}

func TestTransportReadinessExpiredBeforeTimerCallback(t *testing.T) {
	ctx, closed := newTransportReadTest(t)
	previousProcs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })
	// Stay on this goroutine for a short budget. Even if a timer callback is
	// delayed by the scheduler, the final decision must check elapsed time.
	const budget = 100 * time.Microsecond
	if withTransportInitialization(ctx, budget, func(func() bool) bool {
		until := time.Now().Add(2 * budget)
		for time.Now().Before(until) {
		}
		return true
	}) {
		t.Fatal("expired initialization succeeded")
	}
	if closed.Load() != 1 {
		t.Fatal("expired initialization did not close the connection")
	}
}

func TestTransportReadinessCompletionRacesClose(t *testing.T) {
	for range 32 {
		ctx, closes := newTransportReadTest(t)
		closed := make(chan struct{})
		withTransportInitialization(ctx, time.Hour, func(func() bool) bool {
			go func() {
				_ = ctx.Websocket.Load().Close()
				close(closed)
			}()
			return true
		})
		readinessWait(t, closed, "concurrent close")
		if closes.Load() != 1 || ctx.Websocket.Load().ListenerCount("close") != 1 {
			t.Fatalf("concurrent completion duplicated close or retained listeners: closes=%d listeners=%d", closes.Load(), ctx.Websocket.Load().ListenerCount("close"))
		}
	}
}
