package types

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"
	"weak"
)

//go:noinline
func subscriptionWithCapturedHttpContext(once bool) (Callable, weak.Pointer[HttpContext]) {
	// The request has no cancellation registration that could retain the context.
	ctx := NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	subscribe := ctx.OnWithCancel
	if once {
		subscribe = ctx.OnceWithCancel
	}
	stop := subscribe("close", func(...any) { runtime.KeepAlive(ctx) })
	return stop, weak.Make(ctx)
}

func TestCanceledHttpContextSubscriptionReleasesContext(t *testing.T) {
	for _, once := range []bool{false, true} {
		stop, ctx := subscriptionWithCapturedHttpContext(once)
		defer func() { runtime.KeepAlive(stop) }()
		stop()

		deadline := time.Now().Add(3 * time.Second)
		for {
			runtime.GC()
			if ctx.Value() == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("canceled subscription retains the HTTP context through its cleanup function (once=%v)", once)
			}
			time.Sleep(10 * time.Millisecond)
		}
		stop() // Cleanup remains safe after the HTTP context is collected.
	}
}
