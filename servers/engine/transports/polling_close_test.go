package transports

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type pausedPollingSend struct {
	Transport
	paused  atomic.Bool
	entered chan struct{}
	resume  <-chan struct{}
}

func (p *pausedPollingSend) SetWritable(writable bool) {
	p.Transport.SetWritable(writable)
	if !writable && p.paused.CompareAndSwap(false, true) {
		close(p.entered)
		<-p.resume
	}
}

func TestPollingSendClaimSurvivesConcurrentClose(t *testing.T) {
	response := httptest.NewRecorder()
	ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	p.OnRequest(ctx)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	paused := &pausedPollingSend{Transport: p.Transport, entered: make(chan struct{}), resume: resume}
	p.Transport = paused
	sent, closed := make(chan struct{}), make(chan struct{})
	go func() {
		p.Send([]*packet.Packet{{Type: packet.MESSAGE, Data: types.NewStringBufferString("message")}})
		close(sent)
	}()
	select {
	case <-paused.entered:
	case <-time.After(time.Second):
		t.Fatal("Send did not claim the pending GET")
	}
	go func() { p.OnClose(); close(closed) }()
	select {
	case <-closed:
		// An unsynchronized shutdown can return while Send is between
		// claiming writable and submitting the response to the queue.
	case <-time.After(20 * time.Millisecond):
		// With shared ownership, close waits for Send to release its claim.
		// Bound only this test barrier so the paused Send can continue.
	}
	release()
	<-sent
	<-closed
	p.writeQueue.Close()
	if !ctx.IsDone() {
		t.Fatal("accepted GET retained after Send and OnClose both completed")
	}
	if response.Code != http.StatusOK || response.Body.String() != "4message" {
		t.Fatalf("response = (%d, %q), want (200, 4message)", response.Code, response.Body.String())
	}
	p.reqMu.Lock()
	pending := p.req != nil
	p.reqMu.Unlock()
	if pending {
		t.Fatal("completed response retained its request slot")
	}
}

type pausedPollingCloseCheck struct {
	Transport
	paused  atomic.Bool
	entered chan struct{}
	resume  <-chan struct{}
}

func (p *pausedPollingCloseCheck) Writable() bool {
	writable := p.Transport.Writable()
	if !writable && p.paused.CompareAndSwap(false, true) {
		close(p.entered)
		<-p.resume
	}
	return writable
}

func TestPollingGetDuringClosePublication(t *testing.T) {
	for _, protocol := range []string{"3", "4"} {
		t.Run("EIO"+protocol, func(t *testing.T) {
			response := httptest.NewRecorder()
			ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodGet, "/?EIO="+protocol+"&b64=1", nil))
			t.Cleanup(ctx.Flush)
			p := NewPolling(ctx).(*polling)
			p.closeTimeout = time.Hour
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			paused := &pausedPollingCloseCheck{Transport: p.Transport, entered: make(chan struct{}), resume: resume}
			p.Transport = paused
			t.Cleanup(func() {
				release()
				if pending := p.shouldClose.Swap(nil); pending != nil {
					(*pending)()
				}
				p.OnClose()
				p.writeQueue.Close()
			})
			returned, registered := make(chan struct{}), make(chan struct{})
			var callbacks atomic.Int32
			go func() { p.Close(func() { callbacks.Add(1); p.OnClose() }); close(returned) }()
			select {
			case <-paused.entered:
			case <-time.After(time.Second):
				t.Fatal("close did not check writable")
			}
			go func() { p.OnRequest(ctx); close(registered) }()
			select {
			case <-registered:
				// Before the fix, GET can finish registering before the pending
				// close action exists, leaving no task to answer this request.
			case <-time.After(20 * time.Millisecond):
				// Registration now shares the close lock. Release the paused
				// closer so this test does not wait on its own barrier.
			}
			release()
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("Close did not return")
			}
			select {
			case <-registered:
			case <-time.After(time.Second):
				t.Fatal("GET registration did not return")
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Fatal("registered GET waited for the close timeout")
			}
			p.writeQueue.Close()
			want := "6\x1e1"
			if protocol == "3" {
				want = "1:61:1"
			}
			if response.Code != http.StatusOK || response.Body.String() != want || callbacks.Load() != 1 || p.shouldClose.Load() != nil {
				t.Fatalf("response=(%d,%q) callbacks=%d pending close=%v", response.Code, response.Body.String(), callbacks.Load(), p.shouldClose.Load() != nil)
			}
		})
	}
}

type pausedPollingReadDeadline struct {
	http.ResponseWriter
	entered chan struct{}
	resume  <-chan struct{}
}

func (w *pausedPollingReadDeadline) SetReadDeadline(time.Time) error {
	close(w.entered)
	<-w.resume
	return nil
}

func TestPollingPeerCloseBeforeCloseDecisionCompletesCallback(t *testing.T) {
	interrupted, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	reading, finishBody := make(chan struct{}), make(chan struct{})
	releaseBody := sync.OnceFunc(func() { close(finishBody) })
	defer releaseBody()
	body := pollingPostReadFunc(func([]byte) (int, error) {
		close(reading)
		<-finishBody
		return 0, io.EOF
	})
	response := &pausedPollingReadDeadline{ResponseWriter: httptest.NewRecorder(), entered: interrupted, resume: resume}
	ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodPost, "/?EIO=4", body))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	p.SetMaxHttpBufferSize(100)
	p.closeTimeout = time.Hour
	t.Cleanup(func() {
		release()
		releaseBody()
		if pending := p.shouldClose.Swap(nil); pending != nil {
			(*pending)()
		}
		p.OnClose()
		p.writeQueue.Close()
	})
	var callbacks, closes atomic.Int32
	_ = p.On("close", func(...any) { closes.Add(1) })
	postDone := make(chan struct{})
	go func() { p.OnRequest(ctx); close(postDone) }()
	select {
	case <-reading:
	case <-time.After(time.Second):
		t.Fatal("POST did not start reading")
	}
	returned := make(chan struct{})
	go func() { p.Close(func() { callbacks.Add(1); p.OnClose() }); close(returned) }()
	select {
	case <-interrupted:
	case <-time.After(time.Second):
		t.Fatal("DoClose did not interrupt the pending POST body")
	}
	// A peer close can win while DoClose is still interrupting the POST body,
	// before it chooses an immediate or buffered close.
	p.OnClose()
	release()
	releaseBody()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("close callback could not reenter OnClose")
	}
	if callbacks.Load() != 1 || closes.Load() != 1 || p.shouldClose.Load() != nil || p.ReadyState() != "closed" {
		t.Fatalf("callbacks=%d close events=%d pending=%v state=%s", callbacks.Load(), closes.Load(), p.shouldClose.Load() != nil, p.ReadyState())
	}
	select {
	case <-postDone:
	case <-time.After(time.Second):
		t.Fatal("POST did not complete after the body was interrupted")
	}
}

type pollingReadDeadlineResponse struct {
	http.ResponseWriter
	abort func()
}

func (w *pollingReadDeadlineResponse) SetReadDeadline(time.Time) error {
	w.abort()
	return nil
}

func TestPollingClosePublishesShutdownBeforeAbortingPost(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	reading := make(chan struct{})
	body := pollingPostReadFunc(func(data []byte) (int, error) {
		close(reading)
		return reader.Read(data)
	})
	response := &pollingReadDeadlineResponse{ResponseWriter: httptest.NewRecorder(), abort: func() {
		_ = reader.CloseWithError(os.ErrDeadlineExceeded)
	}}
	ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodPost, "/?EIO=4", body))
	t.Cleanup(ctx.Flush)
	p := NewPolling(ctx).(*polling)
	p.SetMaxHttpBufferSize(100)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(func() { release(); p.writeQueue.Close() })
	paused := &pausedPollingCloseCheck{Transport: p.Transport, entered: make(chan struct{}), resume: resume}
	p.Transport = paused
	closed := make(chan struct{})
	go func() { p.OnClose(); close(closed) }()
	<-paused.entered
	returned := make(chan struct{})
	go func() { p.OnRequest(ctx); close(returned) }()
	select {
	case <-reading:
	case <-time.After(time.Second):
		t.Fatal("POST did not enter before shutdown was published")
	}
	release()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("close missed the POST admitted during shutdown")
	}
	<-closed
}

func TestPollingPostWaitsForReadAbortBeforeReturningWriter(t *testing.T) {
	for _, stage := range []string{"body_eof", "invalid_content"} {
		t.Run(stage, func(t *testing.T) {
			reading, finishBody := make(chan struct{}), make(chan struct{})
			resumeDeadline := make(chan struct{})
			releaseBody := sync.OnceFunc(func() { close(finishBody) })
			releaseDeadline := sync.OnceFunc(func() { close(resumeDeadline) })
			body := pollingPostReadFunc(func([]byte) (int, error) {
				close(reading)
				<-finishBody
				return 0, io.EOF
			})
			response := &pausedPollingReadDeadline{ResponseWriter: httptest.NewRecorder(), entered: make(chan struct{}), resume: resumeDeadline}
			request := httptest.NewRequest(http.MethodPost, "/?EIO=4", body)
			if stage == "invalid_content" {
				request.Header.Set("Content-Type", "application/octet-stream")
			}
			ctx := types.NewHttpContext(response, request)
			t.Cleanup(ctx.Flush)
			p := NewPolling(ctx).(*polling)
			p.SetMaxHttpBufferSize(100)
			if stage == "invalid_content" {
				p.Transport = &pausedPostProtocol{Transport: p.Transport, entered: reading, resume: finishBody}
			}
			t.Cleanup(func() { releaseBody(); releaseDeadline(); p.writeQueue.Close() })
			returned := make(chan struct{})
			go func() { p.OnRequest(ctx); close(returned) }()
			<-reading
			closed := make(chan struct{})
			go func() { p.OnClose(); close(closed) }()
			<-response.entered
			releaseBody()
			select {
			case <-returned:
				t.Fatal("POST returned its writer while the deadline operation was active")
			case <-time.After(25 * time.Millisecond):
			}
			releaseDeadline()
			select {
			case <-returned:
			case <-time.After(time.Second):
				t.Fatal("POST did not return after the deadline operation finished")
			}
			<-closed
		})
	}
}
