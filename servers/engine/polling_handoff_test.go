package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

type handoffPostBuilder struct {
	transports.PollingBuilder
	entered  chan struct{}
	resume   <-chan struct{}
	readBody bool
}

func (b *handoffPostBuilder) New(ctx *types.HttpContext) transports.Transport {
	p := &handoffPostPolling{Polling: transports.NewPolling(ctx), handoff: b}
	p.Prototype(p)
	return p
}

type handoffPostPolling struct {
	transports.Polling
	handoff *handoffPostBuilder
}

func (p *handoffPostPolling) OnRequest(ctx *types.HttpContext) {
	if ctx.Method() == http.MethodPost {
		if p.handoff.readBody {
			ctx.Request().Body = &handoffPostBody{ReadCloser: ctx.Request().Body, handoff: p.handoff}
		} else {
			close(p.handoff.entered)
			<-p.handoff.resume
		}
	}
	p.Polling.OnRequest(ctx)
}

type handoffPostBody struct {
	io.ReadCloser
	handoff *handoffPostBuilder
	paused  atomic.Bool
}

func (b *handoffPostBody) Read(data []byte) (int, error) {
	n, err := b.ReadCloser.Read(data)
	if n > 0 && b.paused.CompareAndSwap(false, true) {
		close(b.handoff.entered)
		<-b.handoff.resume
	}
	return n, err
}

func TestPollingPostDuringUpgradeHandoff(t *testing.T) {
	for _, test := range []struct {
		name     string
		readBody bool
		status   int
	}{
		{"before_admission", false, http.StatusBadRequest},
		{"reading_body", true, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			options := config.DefaultServerOptions()
			options.SetTransports(types.NewSet[transports.TransportCtor](&handoffPostBuilder{entered: entered, resume: resume, readBody: test.readBody}, &transports.WebSocketBuilder{}))
			server := NewServer(options)
			network := httptest.NewServer(http.HandlerFunc(server.ServeHTTP))
			t.Cleanup(func() { release(); server.Close(); network.Close() })
			client := &http.Client{Timeout: 2 * time.Second}
			t.Cleanup(client.CloseIdleConnections)
			endpoint := network.URL + "/engine.io/?EIO=4&transport=polling"
			req, _ := http.NewRequest(http.MethodGet, endpoint, nil)
			response := readPollingResponse(client, req)
			if response.err != nil || response.status != http.StatusOK {
				t.Fatalf("handshake=%#v", response)
			}
			var handshake struct{ Sid string }
			if err := json.Unmarshal([]byte(response.body[1:]), &handshake); err != nil {
				t.Fatal(err)
			}
			socket, ok := server.Clients().Load(handshake.Sid)
			if !ok {
				t.Fatal("missing session")
			}
			upgraded := make(chan struct{})
			var messages atomic.Int32
			_ = socket.On("message", func(args ...any) {
				messages.Add(1)
				socket.Send(types.NewStringBufferString(args[0].(types.BufferInterface).String()), nil, nil)
			})
			_ = socket.Once("upgrade", func(...any) { close(upgraded) })
			type result struct {
				status int
				err    error
			}
			completed := make(chan result, 1)
			go func() {
				request, _ := http.NewRequest(http.MethodPost, endpoint+"&sid="+handshake.Sid, strings.NewReader("4inflight"))
				response := readPollingResponse(client, request)
				completed <- result{response.status, response.err}
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("POST did not reach its handoff boundary")
			}
			ws, _, err := websocket.DefaultDialer.Dial(strings.Replace(network.URL, "http:", "ws:", 1)+"/engine.io/?EIO=4&transport=websocket&sid="+handshake.Sid, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ws.Close() }()
			_ = ws.SetReadDeadline(time.Now().Add(time.Second))
			if err := ws.WriteMessage(websocket.TextMessage, []byte("2probe")); err != nil {
				t.Fatal(err)
			}
			if _, probe, err := ws.ReadMessage(); err != nil || string(probe) != "3probe" {
				t.Fatalf("probe=%q %v", probe, err)
			}
			if err := ws.WriteMessage(websocket.TextMessage, []byte("5")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-upgraded:
			case <-time.After(time.Second):
				t.Fatal("upgrade did not finish")
			}
			release()
			post := <-completed
			if post.err != nil || post.status != test.status || messages.Load() != 0 {
				t.Fatalf("POST status=%d err=%v messages=%d", post.status, post.err, messages.Load())
			}
			if err := ws.WriteMessage(websocket.TextMessage, []byte("4after")); err != nil {
				t.Fatal(err)
			}
			if _, echo, err := ws.ReadMessage(); err != nil || string(echo) != "4after" {
				t.Fatalf("upgraded transport echo=%q err=%v", echo, err)
			}
		})
	}
}
