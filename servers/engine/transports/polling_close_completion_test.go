package transports

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestPollingPeerCloseCompletesBufferedClose(t *testing.T) {
	for _, protocol := range []string{"3", "4"} {
		for _, stage := range []string{"no_poll", "queued_close", "claimed_close"} {
			t.Run("EIO"+protocol+"/"+stage, func(t *testing.T) {
				newRequest := func() (*types.HttpContext, *httptest.ResponseRecorder) {
					recorder := httptest.NewRecorder()
					ctx := types.NewHttpContext(recorder, httptest.NewRequest(http.MethodGet, "/?EIO="+protocol+"&b64=1", nil))
					t.Cleanup(ctx.Flush)
					return ctx, recorder
				}
				first, _ := newRequest()
				pending, response := newRequest()
				p := NewPolling(first).(*polling)
				p.closeTimeout = time.Hour
				entered, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				t.Cleanup(func() {
					release()
					if closeAction := p.shouldClose.Swap(nil); closeAction != nil {
						(*closeAction)()
					}
					p.OnClose()
					p.writeQueue.Close()
				})
				var callbacks, closes atomic.Int32
				_ = p.On("close", func(...any) { closes.Add(1) })
				switch stage {
				case "queued_close":
					// Hold the prior response's drain after it released its GET.
					// The next CLOSE batch stays queued without claiming shouldClose.
					_ = p.Once("drain", func(...any) { close(entered); <-resume })
					p.OnRequest(first)
					p.Send([]*packet.Packet{{Type: packet.MESSAGE, Data: types.NewStringBufferString("prior")}})
					select {
					case <-entered:
					case <-time.After(time.Second):
						t.Fatal("prior response did not reach drain")
					}
				case "claimed_close":
					// By the headers event, send has already taken shouldClose and
					// added CLOSE to its payload, but has not written the response.
					_ = p.Once("headers", func(...any) { close(entered); <-resume })
				}
				p.Close(func() {
					callbacks.Add(1)
					if stage != "claimed_close" && p.ReadyState() != "closed" {
						t.Error("peer-close completion ran before the close event")
					}
					p.OnClose() // Completion remains safe to reenter.
				})
				if stage != "no_poll" {
					p.OnRequest(pending)
				}
				if stage == "claimed_close" {
					select {
					case <-entered:
					case <-time.After(time.Second):
						t.Fatal("CLOSE payload did not reach headers")
					}
				}
				payload := "1"
				if protocol == "3" {
					payload = "1:1"
				}
				p.OnData(types.NewStringBufferString(payload))
				if callbacks.Load() != 1 || closes.Load() != 1 {
					t.Errorf("peer close left callbacks=%d close events=%d, want one of each", callbacks.Load(), closes.Load())
				}
				release()
				if stage != "no_poll" {
					select {
					case <-pending.Done():
					case <-time.After(time.Second):
						t.Fatal("queued CLOSE response did not finish")
					}
				}
				p.writeQueue.Close()
				if stage != "no_poll" {
					want := "6\x1e1"
					if protocol == "3" {
						want = "1:61:1"
					}
					if response.Code != http.StatusOK || response.Body.String() != want {
						t.Fatalf("response=(%d,%q), want (200,%q)", response.Code, response.Body.String(), want)
					}
				}
				if callbacks.Load() != 1 || closes.Load() != 1 {
					t.Fatalf("callbacks=%d closes=%d, want one of each", callbacks.Load(), closes.Load())
				}
			})
		}
	}
}

func TestPollingPeerCloseReleasesCloseTimer(t *testing.T) {
	reference := func() weak.Pointer[polling] {
		ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
		defer ctx.Flush()
		p := NewPolling(ctx).(*polling)
		p.closeTimeout = time.Hour
		p.Close()
		p.OnData(types.NewStringBufferString("1"))
		p.writeQueue.Close()
		return weak.Make(p)
	}()
	// Clean up the old implementation's live timer if the assertion fails.
	defer func() {
		if p := reference.Value(); p != nil {
			if closeAction := p.shouldClose.Load(); closeAction != nil {
				(*closeAction)()
			}
		}
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if reference.Value() == nil {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("peer-closed polling transport is still retained by its close timer")
}
