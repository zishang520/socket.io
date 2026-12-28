package engine

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

// An extension may synchronously report drain from Send. Callbacks must have
// the same ownership and reentry behavior as the built-in asynchronous writes.
type immediateSocketTransport struct {
	transports.Transport
	sent  atomic.Int32
	names atomic.Int32
}

func (t *immediateSocketTransport) Name() string {
	t.names.Add(1)
	return transports.POLLING
}

func (t *immediateSocketTransport) Send(packets []*packet.Packet) {
	t.sent.Add(int32(len(packets)))
	t.Emit("drain")
}

func (t *immediateSocketTransport) DoClose(done types.Callable) {
	t.SetWritable(false)
	t.OnClose()
	if done != nil {
		done()
	}
}

func socketWithImmediateTransport(t *testing.T) (*socket, *immediateSocketTransport) {
	t.Helper()
	s := MakeSocket().(*socket)
	s.readyState.Store("open")
	s.server = NewServer(nil)
	transport := &immediateSocketTransport{Transport: transports.MakeTransport()}
	transport.Prototype(transport)
	transport.SetWritable(true)
	s.setTransport(transport)
	return s, transport
}

func TestSocketSendReentry(t *testing.T) {
	for _, event := range []types.EventName{"flush", "drain", "server flush", "server drain", "callback"} {
		t.Run(string(event), func(t *testing.T) {
			s, transport := socketWithImmediateTransport(t)
			reenter := func(...any) { s.Send(strings.NewReader("nested"), nil, nil) }
			var callback SendCallback
			switch event {
			case "callback":
				callback = func(transports.Transport) { reenter() }
			case "server flush", "server drain":
				_ = s.server.Once(types.EventName(strings.TrimPrefix(string(event), "server ")), reenter)
			default:
				_ = s.Once(event, reenter)
			}
			done := make(chan struct{})
			go func() {
				s.Send(strings.NewReader("outer"), nil, callback)
				close(done)
			}()
			readinessWait(t, done, "Send reentry from "+string(event))
			if got := transport.sent.Load(); got != 2 {
				t.Fatalf("sent %d packets, want outer and nested packets", got)
			}
			s.Close(true)
		})
	}
}

func TestSocketSendCallbackBelongsToItsBatch(t *testing.T) {
	s, transport := socketWithImmediateTransport(t)
	entered, resume := make(chan struct{}), make(chan struct{})
	_ = s.Once("flush", func(...any) { close(entered); <-resume })
	doneA, doneB := make(chan struct{}), make(chan struct{})
	observed := make(chan int32, 1)
	go func() { s.Send(strings.NewReader("first"), nil, nil); close(doneA) }()
	readinessWait(t, entered, "first batch flush")
	go func() {
		s.Send(strings.NewReader("second"), nil, func(transports.Transport) { observed <- transport.sent.Load() })
		close(doneB)
	}()
	// Pause at the actual second enqueue, before allowing the first batch to
	// reach the transport. Its drain must not claim the second callback.
	queued := func() bool {
		s.flushMu.Lock()
		defer s.flushMu.Unlock()
		return len(s.pendingCallbacks) != 0
	}
	deadline := time.Now().Add(time.Second)
	for !queued() && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if !queued() {
		close(resume)
		t.Fatal("second callback was not queued")
	}
	close(resume)
	readinessWait(t, doneA, "first Send completion")
	readinessWait(t, doneB, "second Send completion")
	select {
	case sent := <-observed:
		if sent != 2 {
			t.Fatalf("second callback fired after only %d packets were sent", sent)
		}
	default:
		t.Fatal("second callback missing")
	}
	s.Close(true)
}

func TestSocketCloseDuringSend(t *testing.T) {
	for _, event := range []types.EventName{"packetCreate", "flush", "drain"} {
		for _, discard := range []bool{false, true} {
			name := string(event) + "/graceful"
			if discard {
				name = string(event) + "/discard"
			}
			t.Run(name, func(t *testing.T) {
				s, transport := socketWithImmediateTransport(t)
				var closes atomic.Int32
				_ = s.On("close", func(...any) { closes.Add(1) })
				_ = s.Once(event, func(...any) { s.Close(discard) })
				done := make(chan struct{})
				go func() { s.Send(strings.NewReader("payload"), nil, nil); close(done) }()
				readinessWait(t, done, "close during "+string(event))
				wantSent := int32(1)
				if event == "packetCreate" || (event == "flush" && discard) {
					wantSent = 0
				}
				if got := transport.sent.Load(); got != wantSent {
					t.Fatalf("sent %d packets, want %d", got, wantSent)
				}
				if s.ReadyState() != "closed" || closes.Load() != 1 {
					t.Fatalf("close state=%s events=%d", s.ReadyState(), closes.Load())
				}
				if len(s.writeBuffer) != 0 || len(s.pendingCallbacks) != 0 || s.active.Load() != nil || s.retired != nil || s.stopRetired != nil {
					t.Fatal("closed socket retained outgoing packets or callbacks")
				}
			})
		}
	}
}

func TestSocketGracefulCloseWaitsForBufferedPackets(t *testing.T) {
	s, transport := socketWithImmediateTransport(t)
	transport.SetWritable(false)
	var callbacks atomic.Int32
	s.Send(strings.NewReader("buffered"), nil, func(transports.Transport) { callbacks.Add(1) })
	s.Close(false)
	if s.ReadyState() != "closing" || transport.sent.Load() != 0 {
		t.Fatal("graceful close did not wait for buffered data")
	}
	transport.SetWritable(true)
	transport.Emit("ready")
	if s.ReadyState() != "closed" || transport.sent.Load() != 1 || callbacks.Load() != 1 {
		t.Fatalf("state=%s sent=%d callbacks=%d", s.ReadyState(), transport.sent.Load(), callbacks.Load())
	}
}

func TestSocketUpgradeCloseStopsCheckInterval(t *testing.T) {
	s, old := socketWithImmediateTransport(t)
	candidate := &immediateSocketTransport{Transport: transports.MakeTransport()}
	candidate.Prototype(candidate)
	_ = s.Once("upgrading", func(...any) { s.Close(true) })
	s.MaybeUpgrade(candidate)
	candidate.Emit("packet", &packet.Packet{Type: packet.PING, Data: strings.NewReader("probe")})
	initial := old.names.Load()
	time.Sleep(2*DefaultUpgradeCheckInterval + 25*time.Millisecond)
	if got := old.names.Load(); got != initial {
		t.Fatalf("upgrade interval still accessed the closed transport %d times", got-initial)
	}
}

func TestSocketUpgradeClaimsOneCandidate(t *testing.T) {
	s, _ := socketWithImmediateTransport(t)
	defer s.Close(true)
	candidates := []*immediateSocketTransport{
		{Transport: transports.MakeTransport()},
		{Transport: transports.MakeTransport()},
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	for _, candidate := range candidates {
		candidate.Prototype(candidate)
		workers.Go(func() { <-start; s.MaybeUpgrade(candidate) })
	}
	close(start)
	workers.Wait()
	active := 0
	for _, candidate := range candidates {
		if candidate.ListenerCount("packet") != 0 {
			active++
		} else if candidate.ReadyState() != "closed" {
			t.Fatal("rejected candidate remained open")
		}
	}
	if active != 1 {
		t.Fatalf("%d candidates own the same socket upgrade", active)
	}
}

func TestSocketUpgradeIgnoresLateFailure(t *testing.T) {
	s, _ := socketWithImmediateTransport(t)
	defer s.Close(true)
	candidate := &immediateSocketTransport{Transport: transports.MakeTransport()}
	candidate.Prototype(candidate)
	s.MaybeUpgrade(candidate)
	// Emit snapshots listeners before invoking them. A concurrent error may
	// already have captured this registration when UPGRADE removes it.
	lateFailure := candidate.Listeners("error")[0]
	candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
	lateFailure(errors.New("already captured failure"))
	if !s.Upgraded() || s.Transport() != candidate || s.ReadyState() != "open" || candidate.ReadyState() != "open" {
		t.Fatalf("late failure closed successful upgrade: socket=%s candidate=%s", s.ReadyState(), candidate.ReadyState())
	}
}

type heldUpgradeCleanupTransport struct {
	*immediateSocketTransport
	held    atomic.Bool
	entered chan struct{}
	resume  chan struct{}
}

func (t *heldUpgradeCleanupTransport) RemoveListener(event types.EventName, listener types.EventListener) bool {
	if event == "packet" && t.held.CompareAndSwap(false, true) {
		close(t.entered)
		<-t.resume
	}
	return t.Transport.RemoveListener(event, listener)
}

func TestSocketUpgradeTimeoutOwnsFailure(t *testing.T) {
	s, old := socketWithImmediateTransport(t)
	defer s.Close(true)
	s.server.Opts().SetUpgradeTimeout(10 * time.Millisecond)
	candidate := &heldUpgradeCleanupTransport{
		immediateSocketTransport: &immediateSocketTransport{Transport: transports.MakeTransport()},
		entered:                  make(chan struct{}), resume: make(chan struct{}),
	}
	candidate.Prototype(candidate)
	s.MaybeUpgrade(candidate)
	readinessWait(t, candidate.entered, "expired candidate cleanup")
	// The timeout has claimed failure, but its listener removal has not yet
	// completed. A packet captured in that window cannot revive the candidate.
	candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
	close(candidate.resume)
	if s.Upgraded() || s.Transport() != old || s.ReadyState() != "open" {
		t.Fatal("UPGRADE revived an expired candidate")
	}
}
