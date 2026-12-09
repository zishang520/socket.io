package transports

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type pendingPostWriter struct {
	*httptest.ResponseRecorder
	written chan struct{}
	resume  <-chan struct{}
}

func (w *pendingPostWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(data)
	close(w.written)
	<-w.resume
	return n, err
}

func TestPollingPostOwnershipFollowsResponseCommit(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(strconv.FormatBool(committed), func(t *testing.T) {
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(release)
			recorder := httptest.NewRecorder()
			var writer http.ResponseWriter = recorder
			if committed {
				writer = &pendingPostWriter{recorder, entered, resume}
			}
			first := types.NewHttpContext(writer, httptest.NewRequest(http.MethodPost, "/?EIO=4", strings.NewReader("4first")))
			t.Cleanup(first.Flush)
			p := NewPolling(first).(*polling)
			t.Cleanup(p.writeQueue.Close)
			p.SetMaxHttpBufferSize(100)
			if !committed {
				_ = p.Once("headers", func(...any) { close(entered); <-resume })
			}
			var packets atomic.Int32
			_ = p.On("packet", func(...any) { packets.Add(1) })
			finished := make(chan struct{})
			go func() { p.OnRequest(first); close(finished) }()
			<-entered
			secondRecorder := httptest.NewRecorder()
			second := types.NewHttpContext(secondRecorder, httptest.NewRequest(http.MethodPost, "/?EIO=4", strings.NewReader("4second")))
			t.Cleanup(second.Flush)
			p.OnRequest(second)
			release()
			<-finished
			wantStatus, wantPackets := http.StatusBadRequest, int32(1)
			if committed {
				wantStatus, wantPackets = http.StatusOK, 2
			}
			if secondRecorder.Code != wantStatus || packets.Load() != wantPackets || p.dataCtx.Load() != nil {
				t.Fatalf("second status=%d packets=%d pending=%v", secondRecorder.Code, packets.Load(), p.dataCtx.Load() != nil)
			}
		})
	}
}

type pausedPostProtocol struct {
	Transport
	entered chan struct{}
	resume  <-chan struct{}
}

func (p *pausedPostProtocol) Protocol() int {
	p.entered <- struct{}{}
	<-p.resume
	return p.Transport.Protocol()
}

func TestPollingConcurrentPostsHaveSingleOwner(t *testing.T) {
	newPost := func() (*types.HttpContext, *httptest.ResponseRecorder) {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/?EIO=3", bytes.NewReader([]byte{0, 2, 255, '4', 'a'}))
		request.Header.Set("Content-Type", "application/octet-stream")
		ctx := types.NewHttpContext(recorder, request)
		t.Cleanup(ctx.Flush)
		return ctx, recorder
	}
	first, firstResponse := newPost()
	second, secondResponse := newPost()
	p := NewPolling(first).(*polling)
	t.Cleanup(p.writeQueue.Close)
	p.SetMaxHttpBufferSize(100)
	resume := make(chan struct{})
	paused := &pausedPostProtocol{Transport: p.Transport, entered: make(chan struct{}, 2), resume: resume}
	p.Transport = paused
	var packets atomic.Int32
	_ = p.On("packet", func(...any) { packets.Add(1) })
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	go func() { p.OnRequest(first); close(firstDone) }()
	<-paused.entered
	go func() { p.OnRequest(second); close(secondDone) }()
	select {
	case <-paused.entered:
	case <-secondDone:
	case <-time.After(time.Second):
		t.Error("second POST neither rejected nor entered")
	}
	close(resume)
	<-firstDone
	<-secondDone
	if firstResponse.Code != http.StatusOK || secondResponse.Code != http.StatusBadRequest || packets.Load() != 1 {
		t.Fatalf("first=%d second=%d packets=%d", firstResponse.Code, secondResponse.Code, packets.Load())
	}
}

func TestPollingPostRejectsIncompleteBody(t *testing.T) {
	for _, test := range []struct {
		name   string
		body   io.Reader
		limit  int64
		status int
	}{
		{"unknown_length_oversize", strings.NewReader("4abcEXTRA"), 4, http.StatusRequestEntityTooLarge},
		{"reader_error", &pollingFailReader{err: errors.New("body failed")}, 100, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/?EIO=4", test.body)
			request.ContentLength = -1
			ctx := types.NewHttpContext(recorder, request)
			t.Cleanup(ctx.Flush)
			p := NewPolling(ctx).(*polling)
			t.Cleanup(p.writeQueue.Close)
			p.SetMaxHttpBufferSize(test.limit)
			packets := 0
			_ = p.On("packet", func(...any) { packets++ })
			p.OnRequest(ctx)
			if recorder.Code != test.status || packets != 0 || p.dataCtx.Load() != nil {
				t.Fatalf("status=%d packets=%d pending=%v", recorder.Code, packets, p.dataCtx.Load() != nil)
			}
		})
	}
}

func TestPollingPostErrorCanFinalizeItsRequest(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/?EIO=4", &pollingFailReader{err: errors.New("body failed")})
	ctx := types.NewHttpContext(httptest.NewRecorder(), request)
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	t.Cleanup(p.writeQueue.Close)
	p.SetMaxHttpBufferSize(100)
	_ = p.On("error", func(...any) {
		ctx.Flush()
		select {
		case <-ctx.Done():
		default:
			t.Error("POST error callback cannot finish its own response")
		}
	})
	p.OnRequest(ctx)
}

func TestPollingPostWriteFailureReportsErrorAfterResponseEnds(t *testing.T) {
	writeErr := errors.New("POST response failed")
	ctx := types.NewHttpContext(&failedPollingResponse{httptest.NewRecorder(), writeErr}, httptest.NewRequest(http.MethodPost, "/?EIO=4", strings.NewReader("4payload")))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	t.Cleanup(p.writeQueue.Close)
	p.SetMaxHttpBufferSize(100)
	reported := 0
	_ = p.On("error", func(args ...any) {
		reported++
		if !errors.Is(args[0].(error), writeErr) {
			t.Errorf("error=%v, want %v", args[0], writeErr)
		}
		select {
		case <-ctx.Done():
		default:
			t.Error("error callback ran before the response scope ended")
		}
		p.Discard()
		p.Close()
	})
	p.OnRequest(ctx)
	if reported != 1 || p.ReadyState() != "closed" || p.dataCtx.Load() != nil {
		t.Fatalf("errors=%d state=%s pending=%v", reported, p.ReadyState(), p.dataCtx.Load() != nil)
	}
}

type pollingPostReadFunc func([]byte) (int, error)

func (f pollingPostReadFunc) Read(data []byte) (int, error) { return f(data) }

func TestPollingPostDiscardedWhileReadingBody(t *testing.T) {
	var p *polling
	body := strings.NewReader("4inflight")
	reader := pollingPostReadFunc(func(data []byte) (int, error) {
		n, err := body.Read(data)
		p.Discard()
		return n, err
	})
	recorder := httptest.NewRecorder()
	ctx := types.NewHttpContext(recorder, httptest.NewRequest(http.MethodPost, "/?EIO=4", reader))
	t.Cleanup(ctx.Flush)
	p = NewPolling(ctx).(*polling)
	t.Cleanup(p.writeQueue.Close)
	p.SetMaxHttpBufferSize(100)
	packets := 0
	_ = p.On("packet", func(...any) { packets++ })
	p.OnRequest(ctx)
	if recorder.Code != http.StatusBadRequest || packets != 0 || p.dataCtx.Load() != nil {
		t.Fatalf("status=%d packets=%d pending=%v", recorder.Code, packets, p.dataCtx.Load() != nil)
	}
}

func TestPollingCloseTimeoutAndPollShareCompletion(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx := types.NewHttpContext(recorder, httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	t.Cleanup(p.writeQueue.Close)
	p.closeTimeout = time.Millisecond
	entered, resume, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	_ = p.Once("close", func(...any) { close(closed) })
	var calls atomic.Int32
	p.Close(func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-resume
		}
	})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("close timeout did not enter its callback")
	}
	p.OnRequest(ctx)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("pending close did not answer the later GET")
	}
	p.writeQueue.Close()
	release()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("transport did not finish closing")
	}
	if calls.Load() != 1 || recorder.Body.String() != "6\x1e1" {
		t.Fatalf("Close callbacks=%d response=%q", calls.Load(), recorder.Body.String())
	}
}

func TestJSONPDecodesEscapedNewlines(t *testing.T) {
	ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=3&j=1", nil))
	t.Cleanup(ctx.Flush)
	j := NewJSONP(ctx).(*jsonp)
	t.Cleanup(j.Polling.(*polling).writeQueue.Close)
	var received string
	_ = j.On("packet", func(args ...any) { received = args[0].(*packet.Packet).Data.(types.BufferInterface).String() })
	for count := 1; count <= 6; count++ {
		want := "before\nafter"
		if count > 1 {
			want = "before" + strings.Repeat("\\", count-1) + "nafter"
		}
		wire := strconv.Itoa(len(want)+1) + ":4before" + strings.Repeat("\\", count) + "nafter"
		j.OnData(types.NewStringBufferString(url.Values{"d": {wire}}.Encode()))
		if received != want {
			t.Errorf("%d slashes: got %q want %q", count, received, want)
		}
	}
}

func TestPollingClosedTransportRejectsPost(t *testing.T) {
	for _, duringRead := range []bool{false, true} {
		t.Run(strconv.FormatBool(duringRead), func(t *testing.T) {
			var p *polling
			payload := strings.NewReader("4late")
			var body io.Reader = payload
			if duringRead {
				body = pollingPostReadFunc(func(data []byte) (int, error) {
					p.OnClose()
					return payload.Read(data)
				})
			}
			response := httptest.NewRecorder()
			ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodPost, "/?EIO=4", body))
			t.Cleanup(ctx.Flush)
			p = NewPolling(ctx).(*polling)
			t.Cleanup(p.writeQueue.Close)
			p.SetMaxHttpBufferSize(100)
			packets := 0
			_ = p.On("packet", func(...any) { packets++ })
			if !duringRead {
				p.OnClose()
			}
			p.OnRequest(ctx)
			if response.Code != http.StatusBadRequest || packets != 0 || p.dataCtx.Load() != nil {
				t.Fatalf("status=%d packets=%d pending=%v", response.Code, packets, p.dataCtx.Load() != nil)
			}
		})
	}
}

func TestPollingPostHeadersCanCloseTransport(t *testing.T) {
	response := httptest.NewRecorder()
	ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodPost, "/?EIO=4", strings.NewReader("4accepted")))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	t.Cleanup(p.writeQueue.Close)
	p.SetMaxHttpBufferSize(100)
	errorsSeen := 0
	_ = p.On("error", func(...any) { errorsSeen++ })
	_ = p.On("headers", func(...any) { p.Discard(); p.Close() })
	p.OnRequest(ctx)
	if response.Code != http.StatusOK || response.Body.String() != "ok" || errorsSeen != 0 {
		t.Fatalf("status=%d body=%q errors=%d", response.Code, response.Body.String(), errorsSeen)
	}
}
