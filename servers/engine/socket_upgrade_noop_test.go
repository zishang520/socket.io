package engine

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func noopPollingFixture(t *testing.T, protocol int) (*socket, *bindingPollingCompletion, *httptest.ResponseRecorder) {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx := types.NewHttpContext(recorder, httptest.NewRequest("GET", "/?EIO="+strconv.Itoa(protocol)+"&b64=1", nil))
	old := &bindingPollingCompletion{Polling: transports.MakePolling(), completed: make(chan func(), 4)}
	old.Prototype(old)
	old.Construct(ctx)
	s := newBindingTestSocket(old)
	s.protocol = protocol
	t.Cleanup(func() { s.Close(true); ctx.Flush() })
	old.OnRequest(ctx)
	return s, old, recorder
}

func noopAwaitCompletion(t *testing.T, old *bindingPollingCompletion) func() {
	t.Helper()
	select {
	case complete := <-old.completed:
		return complete
	case <-time.After(time.Second):
		t.Fatal("polling response did not complete its write")
		return nil
	}
}

func TestUpgradeNoopDoesNotStealFlushingPoll(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		t.Run("EIO"+strconv.Itoa(protocol), func(t *testing.T) {
			s, old, recorder := noopPollingFixture(t, protocol)
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			entered, resume, sent := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			_ = s.Once("flush", func(...any) { close(entered); <-resume })
			go func() { s.Send(strings.NewReader("payload"), nil, nil); close(sent) }()
			readinessWait(t, entered, "application flush listener")
			candidate.Emit("packet", &packet.Packet{Type: packet.PING, Data: strings.NewReader("probe")})
			var stolen bool
			select {
			case complete := <-old.completed:
				stolen = true
				t.Errorf("upgrade NOOP consumed the pending GET during application flush: body=%q", recorder.Body.String())
				complete()
			case <-time.After(3 * DefaultUpgradeCheckInterval):
			}
			release()
			readinessWait(t, sent, "application Send")
			if stolen {
				return
			}
			complete := noopAwaitCompletion(t, old)
			want := "4payload"
			if protocol == 3 {
				want = "8:4payload"
			}
			if body := recorder.Body.String(); body != want {
				t.Errorf("poll response=%q, want %q", body, want)
			}
			complete()
		})
	}
}

func TestUpgradeNoopDrainDoesNotCompleteMessageCallback(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		t.Run("EIO"+strconv.Itoa(protocol), func(t *testing.T) {
			s, old, first := noopPollingFixture(t, protocol)
			var packetCreates, flushes, drains, serverFlushes, serverDrains atomic.Int32
			messageDrained := make(chan struct{}, 2)
			_ = s.On("packetCreate", func(...any) { packetCreates.Add(1) })
			_ = s.On("flush", func(...any) { flushes.Add(1) })
			_ = s.On("drain", func(...any) { drains.Add(1) })
			_ = s.server.On("flush", func(...any) { serverFlushes.Add(1) })
			_ = s.server.On("drain", func(...any) { serverDrains.Add(1); messageDrained <- struct{}{} })
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			candidate.Emit("packet", &packet.Packet{Type: packet.PING, Data: strings.NewReader("probe")})
			completeNoop := noopAwaitCompletion(t, old)
			wantNoop, wantMessage := "6", "4message"
			if protocol == 3 {
				wantNoop, wantMessage = "1:6", "8:4message"
			}
			if first.Body.String() != wantNoop {
				t.Fatalf("initial poll=%q, want upgrade NOOP %q", first.Body.String(), wantNoop)
			}
			if packetCreates.Load() != 0 || flushes.Load() != 0 || drains.Load() != 0 || serverFlushes.Load() != 0 || serverDrains.Load() != 0 {
				t.Fatal("upgrade NOOP emitted application packet or flush events")
			}
			var callbacks atomic.Int32
			s.Send(strings.NewReader("message"), nil, func(transports.Transport) { callbacks.Add(1) })
			second := httptest.NewRecorder()
			ctx := types.NewHttpContext(second, httptest.NewRequest("GET", "/?EIO="+strconv.Itoa(protocol)+"&b64=1", nil))
			defer ctx.Flush()
			old.OnRequest(ctx)
			completeMessage := noopAwaitCompletion(t, old)
			if second.Body.String() != wantMessage {
				t.Fatalf("second poll=%q, want application message %q", second.Body.String(), wantMessage)
			}
			completeNoop()
			if got := callbacks.Load(); got != 0 {
				t.Errorf("NOOP completion executed %d message callbacks before its write completed", got)
			}
			completeMessage()
			if got := callbacks.Load(); got != 1 {
				t.Errorf("message completion executed %d callbacks, want 1", got)
			}
			readinessWait(t, messageDrained, "application batch drain event")
			if packetCreates.Load() != 1 || flushes.Load() != 1 || drains.Load() != 1 || serverFlushes.Load() != 1 || serverDrains.Load() != 1 {
				t.Fatal("application message did not emit exactly one set of packet and flush events")
			}
		})
	}
}
