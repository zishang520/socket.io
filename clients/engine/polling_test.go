package engine

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPollingPauseWhenIdle(t *testing.T) {
	p := MakePolling().(*polling)
	p.SetReadyState(TransportStateOpen)
	p.SetWritable(true)
	p._polling.Store(false)

	var calls atomic.Int32
	p.Pause(func() {
		calls.Add(1)
	})

	if got := calls.Load(); got != 1 {
		t.Fatalf("onPause called %d times, want 1", got)
	}
	if got := p.ReadyState(); got != TransportStatePaused {
		t.Fatalf("ReadyState() = %q, want %q", got, TransportStatePaused)
	}
}

func TestPollingPauseConcurrentPollAndWriteCompletion(t *testing.T) {
	const iterations = 200

	for i := range iterations {
		p := MakePolling().(*polling)
		p.SetReadyState(TransportStateOpen)
		p._polling.Store(true)
		p.SetWritable(false)

		var calls atomic.Int32
		paused := make(chan struct{}, 1)
		start := make(chan struct{})

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			p._polling.Store(false)
			p.Emit("pollComplete")
		}()
		go func() {
			defer wg.Done()
			<-start
			p.SetWritable(true)
			p.Emit("drain")
		}()
		go func() {
			defer wg.Done()
			<-start
			p.Pause(func() {
				calls.Add(1)
				select {
				case paused <- struct{}{}:
				default:
				}
			})
		}()

		close(start)

		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: timed out waiting for Pause callback", i)
		}
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("iteration %d: onPause called %d times, want 1", i, got)
		}
		if got := p.ReadyState(); got != TransportStatePaused {
			t.Fatalf("iteration %d: ReadyState() = %q, want %q", i, got, TransportStatePaused)
		}
	}
}
