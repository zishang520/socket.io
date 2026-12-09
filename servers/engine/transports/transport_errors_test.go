package transports

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/queue"
	"github.com/zishang520/socket.io/v3/pkg/types"
	"github.com/zishang520/socket.io/v3/pkg/webtransport"
)

type failedTransportStream struct {
	net.Conn
	err error
}

func (s *failedTransportStream) Write([]byte) (int, error) { return 0, s.err }

func TestWebTransportWriteFailureStopsBatch(t *testing.T) {
	for _, writeErr := range []error{errors.New("stream write failed"), net.ErrClosed, &webtransport.CloseError{Code: webtransport.CloseAbnormalClosure}, &wt.SessionError{ErrorCode: 0}, &wt.SessionError{ErrorCode: 37}} {
		t.Run(writeErr.Error(), func(t *testing.T) {
			local, peer := net.Pipe()
			defer func() { _ = local.Close() }()
			defer func() { _ = peer.Close() }()
			ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
			t.Cleanup(ctx.Flush)
			w := MakeWebTransport().(*webTransport)
			w.Transport.Construct(ctx)
			w.writeQueue = queue.New()
			w.session = &types.WebTransportConn{
				EventEmitter: types.NewEventEmitter(),
				Conn:         webtransport.NewConn(nil, &failedTransportStream{local, writeErr}, true, 0, 0, nil, nil, nil),
			}
			errorsSeen, completions := 0, 0
			_ = w.session.On("error", func(args ...any) {
				errorsSeen++
				// The framing connection normalizes net.Error, retaining its text.
				if got := args[0].(error); !errors.Is(got, writeErr) && (writeErr != net.ErrClosed || got.Error() != writeErr.Error()) {
					t.Errorf("error=%v", args[0])
				}
			})
			for _, event := range []types.EventName{"drain", "ready"} {
				_ = w.On(event, func(...any) { completions++ })
			}
			next := strings.NewReader("later")
			w.Send([]*packet.Packet{{Type: packet.MESSAGE, Data: strings.NewReader("first")}, {Type: packet.MESSAGE, Data: next}})
			w.writeQueue.Close()
			if errorsSeen != 1 || completions != 0 || next.Len() != 5 {
				t.Fatalf("errors=%d completions=%d remaining=%d", errorsSeen, completions, next.Len())
			}
		})
	}
}

type countedCloseTransport struct {
	Transport
	closes atomic.Int32
}

func (t *countedCloseTransport) DoClose(types.Callable) { t.closes.Add(1) }

func TestTransportConcurrentCloseHasSingleOwner(t *testing.T) {
	for range 100 {
		transport := &countedCloseTransport{Transport: MakeTransport()}
		transport.Prototype(transport)
		var events atomic.Int32
		_ = transport.On("close", func(...any) { events.Add(1) })
		start := make(chan struct{})
		var workers sync.WaitGroup
		for range 32 {
			workers.Go(func() { <-start; transport.Close() })
		}
		close(start)
		workers.Wait()
		for range 32 {
			workers.Go(transport.OnClose)
		}
		workers.Wait()
		if transport.closes.Load() != 1 || events.Load() != 1 || transport.ReadyState() != "closed" {
			t.Fatalf("DoClose=%d close events=%d state=%s", transport.closes.Load(), events.Load(), transport.ReadyState())
		}
	}
}

func TestStreamEncodingFailureDoesNotCompleteBatch(t *testing.T) {
	for _, name := range []string{WEBSOCKET, WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
			t.Cleanup(ctx.Flush)
			var transport Transport
			var writes *queue.Queue
			var raw types.EventEmitter
			if name == WEBSOCKET {
				w := MakeWebSocket().(*websocket)
				w.socket = &types.WebSocketConn{EventEmitter: types.NewEventEmitter()}
				w.writeQueue = queue.New()
				transport, writes, raw = w, w.writeQueue, w.socket.EventEmitter
				w.Transport.Construct(ctx)
			} else {
				w := MakeWebTransport().(*webTransport)
				w.session = &types.WebTransportConn{EventEmitter: types.NewEventEmitter()}
				w.writeQueue = queue.New()
				transport, writes, raw = w, w.writeQueue, w.session.EventEmitter
				w.Transport.Construct(ctx)
			}
			readErr := errors.New("packet reader failed")
			reader := &pollingFailReader{err: readErr}
			errorsSeen, completions := 0, 0
			_ = raw.On("error", func(args ...any) {
				errorsSeen++
				if !errors.Is(args[0].(error), readErr) {
					t.Errorf("error=%v", args[0])
				}
			})
			for _, event := range []types.EventName{"drain", "ready"} {
				_ = transport.On(event, func(...any) { completions++ })
			}
			next := strings.NewReader("later")
			transport.Send([]*packet.Packet{{Type: packet.MESSAGE, Data: reader}, {Type: packet.MESSAGE, Data: next}})
			writes.Close()
			if errorsSeen != 1 || completions != 0 || transport.Writable() || reader.closed != 1 || next.Len() != 5 {
				t.Fatalf("errors=%d completions=%d writable=%v reader closes=%d remaining=%d", errorsSeen, completions, transport.Writable(), reader.closed, next.Len())
			}
		})
	}
}

type failedPollingResponse struct {
	*httptest.ResponseRecorder
	err error
}

func (w *failedPollingResponse) Write([]byte) (int, error) { return 0, w.err }

func TestPollingResponseWriteFailureDoesNotDrain(t *testing.T) {
	writeErr := errors.New("response write failed")
	ctx := types.NewHttpContext(&failedPollingResponse{httptest.NewRecorder(), writeErr}, httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	errorsSeen, drains := 0, 0
	_ = p.On("error", func(args ...any) {
		errorsSeen++
		if !errors.Is(args[0].(error), writeErr) {
			t.Errorf("error=%v", args[0])
		}
	})
	_ = p.On("drain", func(...any) { drains++ })
	p.OnRequest(ctx)
	p.Send([]*packet.Packet{{Type: packet.MESSAGE, Data: strings.NewReader("payload")}})
	p.writeQueue.Close()
	if errorsSeen != 1 || drains != 0 {
		t.Fatalf("errors=%d drains=%d", errorsSeen, drains)
	}
}
