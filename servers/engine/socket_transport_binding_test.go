package engine

import (
	"errors"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type bindingTestTransport struct {
	transports.Transport
	name           string
	sent           atomic.Int32
	onSend         func([]*packet.Packet)
	closingStarted chan struct{}
	closeResume    chan struct{}
}

func (t *bindingTestTransport) Name() string { return t.name }

func (t *bindingTestTransport) Send(packets []*packet.Packet) {
	t.sent.Add(int32(len(packets)))
	if t.onSend != nil {
		t.onSend(packets)
	}
}

func (t *bindingTestTransport) DoClose(done types.Callable) {
	if t.closingStarted != nil {
		close(t.closingStarted)
		<-t.closeResume
	}
	t.SetWritable(false)
	t.OnClose()
	if done != nil {
		done()
	}
}

func newBindingTestTransport(name string) *bindingTestTransport {
	transport := &bindingTestTransport{Transport: transports.MakeTransport(), name: name}
	transport.Prototype(transport)
	transport.SetWritable(true)
	return transport
}

func newBindingTestSocket(transport transports.Transport) *socket {
	s := MakeSocket().(*socket)
	s.readyState.Store("open")
	s.server = NewServer(nil)
	s.setTransport(transport)
	return s
}

func TestSocketIgnoresRetiredTransportEvents(t *testing.T) {
	for _, event := range []types.EventName{"error", "close", "drain", "packet"} {
		t.Run(string(event), func(t *testing.T) {
			old := newBindingTestTransport(transports.POLLING)
			entered, resume, emitted := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			var intercepted atomic.Bool
			// Emit takes both registrations in its actual snapshot. Pause the
			// first callback so the Socket callback resumes after replacement.
			_ = old.On(event, func(...any) {
				if intercepted.CompareAndSwap(false, true) {
					close(entered)
					<-resume
				}
			})
			s := newBindingTestSocket(old)
			defer s.Close(true)
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			var callbacks, packets, messages atomic.Int32
			_ = s.On("packet", func(...any) { packets.Add(1) })
			_ = s.On("message", func(...any) { messages.Add(1) })
			go func() {
				if event == "packet" {
					old.Emit(event, &packet.Packet{Type: packet.MESSAGE, Data: strings.NewReader("retired")})
				} else {
					old.Emit(event, errors.New("old transport failure"))
				}
				close(emitted)
			}()
			readinessWait(t, entered, "old transport event snapshot")
			candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
			if s.Transport() != candidate || !s.Upgraded() {
				t.Fatal("upgrade did not finish")
			}
			if event == "drain" {
				s.Send(strings.NewReader("new batch"), nil, func(transports.Transport) { callbacks.Add(1) })
			}
			release()
			readinessWait(t, emitted, "retired event completion")
			if s.ReadyState() != "open" || candidate.ReadyState() != "open" {
				t.Fatal("retired event closed the current connection")
			}
			if callbacks.Load() != 0 || packets.Load() != 0 || messages.Load() != 0 {
				t.Fatalf("retired event escaped: callbacks=%d packets=%d messages=%d", callbacks.Load(), packets.Load(), messages.Load())
			}
			if event == "drain" {
				candidate.Emit("drain")
				if callbacks.Load() != 1 {
					t.Fatal("current transport did not complete its callback")
				}
			}
			candidate.Emit("packet", &packet.Packet{Type: packet.MESSAGE, Data: strings.NewReader("current")})
			if packets.Load() != 1 || messages.Load() != 1 {
				t.Fatal("current transport packet was suppressed")
			}
			candidate.Emit("error", errors.New("current transport failure"))
			if s.ReadyState() != "closed" {
				t.Fatal("current transport error did not close the socket")
			}
		})
	}
}

func TestSocketGracefulCloseOnDrainWithoutReady(t *testing.T) {
	for _, name := range []string{transports.WEBSOCKET, transports.WEBTRANSPORT} {
		t.Run(name, func(t *testing.T) {
			old := newBindingTestTransport(transports.POLLING)
			s := newBindingTestSocket(old)
			defer s.Close(true)
			s.Send(strings.NewReader("old"), nil, nil)
			current := newBindingTestTransport(name)
			s.MaybeUpgrade(current)
			current.Emit("packet", &packet.Packet{Type: packet.UPGRADE})

			var events []string
			_ = s.On("close", func(...any) { events = append(events, "close") })
			for _, msg := range []string{"first", "last"} {
				s.Send(strings.NewReader(msg), nil, func(transports.Transport) {
					events = append(events, msg)
				})
			}
			s.Close(false)
			old.Emit("drain")
			current.Emit("drain")
			if s.ReadyState() != "closing" || strings.Join(events, ",") != "first" {
				t.Fatalf("before final drain: state=%s events=%v", s.ReadyState(), events)
			}
			// An always-writable transport need not emit another ready event.
			current.Emit("drain")
			if s.ReadyState() != "closed" || strings.Join(events, ",") != "first,last,close" {
				t.Fatalf("after final drain: state=%s events=%v", s.ReadyState(), events)
			}
		})
	}
}

func TestSocketRetiredDrainKeepsBatchOrder(t *testing.T) {
	old := newBindingTestTransport(transports.POLLING)
	s := newBindingTestSocket(old)
	defer s.Close(true)
	var completed []string
	for _, msg := range []string{"first", "second"} {
		s.Send(strings.NewReader(msg), nil, func(sender transports.Transport) {
			if sender != old {
				t.Error("callback ran on the wrong transport")
			}
			completed = append(completed, msg)
		})
	}
	candidate := newBindingTestTransport(transports.WEBSOCKET)
	s.MaybeUpgrade(candidate)
	candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
	s.Send(strings.NewReader("new"), nil, func(transports.Transport) {
		completed = append(completed, "new")
	})
	old.Emit("drain")
	candidate.Emit("drain")
	old.Emit("drain")
	if got := strings.Join(completed, ","); got != "first,new,second" {
		t.Fatalf("callback order = %q", got)
	}
	if old.ListenerCount("drain") != 0 || old.ListenerCount("error") != 0 {
		t.Fatal("last drain retained old write listeners")
	}
}

func TestSocketClosedDuringHandoffRejectsCandidate(t *testing.T) {
	old := newBindingTestTransport(transports.POLLING)
	s := newBindingTestSocket(old)
	candidate := newBindingTestTransport(transports.WEBSOCKET)
	_ = old.Once("close", func(...any) { s.Close(true) })
	_ = s.Once("upgrade", func(...any) { t.Error("upgrade after close") })
	s.MaybeUpgrade(candidate)
	candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
	if s.ReadyState() != "closed" || candidate.ReadyState() != "closed" || s.Transport() != old {
		t.Fatal("closed socket published or retained the candidate")
	}
}

func TestSocketCandidateClosesDuringHandoff(t *testing.T) {
	old := newBindingTestTransport(transports.POLLING)
	old.closingStarted, old.closeResume = make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(old.closeResume) })
	defer release()
	s := newBindingTestSocket(old)
	defer s.Close(true)
	candidate := newBindingTestTransport(transports.WEBSOCKET)
	var closes, upgrades atomic.Int32
	_ = s.On("close", func(...any) { closes.Add(1) })
	_ = s.On("upgrade", func(...any) { upgrades.Add(1) })
	s.MaybeUpgrade(candidate)
	handled := make(chan struct{})
	go func() { candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE}); close(handled) }()
	readinessWait(t, old.closingStarted, "old transport close")
	candidate.Close()
	release()
	readinessWait(t, handled, "upgrade handoff")
	if s.ReadyState() != "closed" || candidate.ReadyState() != "closed" || closes.Load() != 1 {
		t.Fatalf("handoff left socket=%s candidate=%s close events=%d", s.ReadyState(), candidate.ReadyState(), closes.Load())
	}
	if upgrades.Load() != 0 {
		t.Fatal("closed candidate emitted a successful upgrade")
	}
	for _, event := range []types.EventName{"error", "close", "ready", "packet", "drain"} {
		if candidate.ListenerCount(event) != 0 {
			t.Errorf("closed candidate retained %q listeners", event)
		}
	}
}

func TestSocketUpgradeKeepsSendCallbacksWithBinding(t *testing.T) {
	for _, oldFirst := range []bool{false, true} {
		name := "new_drain_first"
		if oldFirst {
			name = "old_drain_first"
		}
		t.Run(name, func(t *testing.T) {
			old := newBindingTestTransport(transports.POLLING)
			s := newBindingTestSocket(old)
			defer s.Close(true)
			var oldCallbacks, newCallbacks atomic.Int32
			s.Send(strings.NewReader("old batch"), nil, func(sender transports.Transport) {
				if sender.Name() != transports.POLLING {
					t.Error("old callback received the new transport")
				}
				oldCallbacks.Add(1)
			})
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
			s.Send(strings.NewReader("new batch"), nil, func(sender transports.Transport) {
				if sender.Name() != transports.WEBSOCKET {
					t.Error("callback received the wrong transport")
				}
				newCallbacks.Add(1)
			})
			if oldFirst {
				old.Emit("drain")
				if oldCallbacks.Load() != 1 || newCallbacks.Load() != 0 {
					t.Fatalf("old drain completed old=%d new=%d callbacks", oldCallbacks.Load(), newCallbacks.Load())
				}
				candidate.Emit("drain")
			} else {
				candidate.Emit("drain")
				if oldCallbacks.Load() != 0 || newCallbacks.Load() != 1 {
					t.Fatalf("new drain completed old=%d new=%d callbacks", oldCallbacks.Load(), newCallbacks.Load())
				}
				old.Emit("drain")
			}
			if oldCallbacks.Load() != 1 || newCallbacks.Load() != 1 {
				t.Fatal("successful send callback was lost during upgrade")
			}
			if old.ListenerCount("drain") != 0 || old.ListenerCount("error") != 0 {
				t.Fatal("completed retired binding retained its listeners")
			}
		})
	}
}

type bindingPollingCompletion struct {
	transports.Polling
	completed chan func()
}

func (p *bindingPollingCompletion) DoWrite(ctx *types.HttpContext, data types.BufferInterface, _ *packet.Options, callback func(error)) {
	body, err := io.ReadAll(data)
	if err == nil {
		ctx.ResponseHeaders().Set("Content-Type", "text/plain; charset=UTF-8")
		ctx.ResponseHeaders().Set("Content-Length", strconv.Itoa(len(body)))
		_, err = ctx.Write(body)
	}
	p.completed <- func() { callback(err) }
}

func TestSocketPollingCompletionAcrossUpgrade(t *testing.T) {
	for _, captured := range []bool{false, true} {
		name := "completion_after_upgrade"
		if captured {
			name = "drain_snapshot_before_upgrade"
		}
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ctx := types.NewHttpContext(recorder, httptest.NewRequest("GET", "/?EIO=4", nil))
			defer ctx.Flush()
			old := &bindingPollingCompletion{Polling: transports.MakePolling(), completed: make(chan func(), 1)}
			old.Prototype(old)
			old.Construct(ctx)
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			if captured {
				_ = old.Once("drain", func(...any) { close(entered); <-resume })
			}
			s := newBindingTestSocket(old)
			defer func() { release(); s.Close(true) }()
			old.OnRequest(ctx)
			var callbacks atomic.Int32
			s.Send(strings.NewReader("delivered"), nil, func(sender transports.Transport) {
				if sender.Name() != transports.POLLING {
					t.Error("successful polling callback received a different transport")
				}
				callbacks.Add(1)
			})
			complete := <-old.completed
			if body := recorder.Body.String(); body != "4delivered" {
				t.Fatalf("visible polling body=%q", body)
			}
			if captured {
				go func() { complete(); close(done) }()
				readinessWait(t, entered, "successful polling drain snapshot")
			}
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
			if callbacks.Load() != 0 {
				t.Fatal("upgrade completed a callback before its successful drain")
			}
			if captured {
				release()
				readinessWait(t, done, "retired polling drain completion")
			} else {
				complete()
			}
			if callbacks.Load() != 1 {
				t.Fatal("successfully delivered polling packet lost its send callback")
			}
			if old.ListenerCount("drain") != 0 || old.ListenerCount("error") != 0 {
				t.Fatal("completed polling binding retained its listeners")
			}
		})
	}
}

func TestSocketCancelsFailedOrClosedBindingCallbacks(t *testing.T) {
	for _, closeSocket := range []bool{false, true} {
		name := "retired_write_error"
		if closeSocket {
			name = "socket_close"
		}
		t.Run(name, func(t *testing.T) {
			old := newBindingTestTransport(transports.POLLING)
			s := newBindingTestSocket(old)
			defer s.Close(true)
			var callbacks atomic.Int32
			s.Send(strings.NewReader("pending"), nil, func(transports.Transport) { callbacks.Add(1) })
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
			if closeSocket {
				s.Close(true)
			} else {
				old.Emit("error", errors.New("retired write failed"))
				if s.ReadyState() != "open" {
					t.Fatal("retired failure closed the active connection")
				}
			}
			old.Emit("drain")
			if callbacks.Load() != 0 || old.ListenerCount("drain") != 0 || old.ListenerCount("error") != 0 {
				t.Fatal("failed or closed binding retained its pending callback or listeners")
			}
			s.flushMu.Lock()
			active := s.active.Load()
			retired := s.retired != nil || s.stopRetired != nil
			s.flushMu.Unlock()
			if (closeSocket && (active != nil || retired)) || (!closeSocket && (active == nil || retired)) {
				t.Fatalf("retained transports active=%v retired=%v", active != nil, retired)
			}
		})
	}
}

func TestSocketFlushListenerUpgradeKeepsSendCallback(t *testing.T) {
	for _, serverEvent := range []bool{false, true} {
		name := "socket"
		if serverEvent {
			name = "server"
		}
		t.Run(name, func(t *testing.T) {
			old := newBindingTestTransport(transports.POLLING)
			s := newBindingTestSocket(old)
			defer s.Close(true)
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			s.MaybeUpgrade(candidate)
			var emitter types.EventEmitter = s
			if serverEvent {
				emitter = s.server
			}
			_ = emitter.Once("flush", func(...any) { candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE}) })
			var callbacks atomic.Int32
			s.Send(strings.NewReader("upgraded batch"), nil, func(sender transports.Transport) {
				if sender.Name() != transports.WEBSOCKET {
					t.Error("callback received the retired sender")
				}
				callbacks.Add(1)
			})
			candidate.Emit("drain")
			if old.sent.Load() != 0 || candidate.sent.Load() != 1 || callbacks.Load() != 1 {
				t.Fatalf("old sends=%d new sends=%d callbacks=%d", old.sent.Load(), candidate.sent.Load(), callbacks.Load())
			}
		})
	}
}

func TestSocketFlushDuringHandoffPreservesBatchOrder(t *testing.T) {
	for _, queueSecond := range []bool{false, true} {
		want := "first"
		if queueSecond {
			want = "first,second"
		}
		t.Run(want, func(t *testing.T) {
			old := newBindingTestTransport(transports.POLLING)
			old.closingStarted, old.closeResume = make(chan struct{}), make(chan struct{})
			releaseOld := sync.OnceFunc(func() { close(old.closeResume) })
			defer releaseOld()
			s := newBindingTestSocket(old)
			defer s.Close(true)
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			var delivered []string
			candidate.onSend = func(packets []*packet.Packet) {
				for _, value := range packets {
					data, _ := io.ReadAll(value.Data)
					delivered = append(delivered, string(data))
				}
			}
			s.MaybeUpgrade(candidate)
			entered, resume, sent := make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseFlush := sync.OnceFunc(func() { close(resume) })
			defer releaseFlush()
			var retained []*packet.Packet
			var original *packet.Packet
			_ = s.Once("flush", func(args ...any) {
				retained = args[0].([]*packet.Packet)
				original = retained[0]
				close(entered)
				<-resume
			})
			var callbacks []string
			go func() {
				s.Send(strings.NewReader("first"), nil, func(transports.Transport) { callbacks = append(callbacks, "first") })
				close(sent)
			}()
			readinessWait(t, entered, "first batch flush")
			upgraded := make(chan struct{})
			go func() { candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE}); close(upgraded) }()
			readinessWait(t, old.closingStarted, "handoff retirement")
			if queueSecond {
				s.Send(strings.NewReader("second"), nil, func(transports.Transport) { callbacks = append(callbacks, "second") })
			}
			releaseFlush()
			readinessWait(t, sent, "pending batch returned during handoff")
			if old.sent.Load() != 0 || candidate.sent.Load() != 0 {
				t.Fatal("batch was sent while there was no active transport")
			}
			releaseOld()
			readinessWait(t, upgraded, "new transport publication")
			candidate.Emit("drain")
			if strings.Join(delivered, ",") != want || strings.Join(callbacks, ",") != want {
				t.Fatalf("delivery=%v callbacks=%v", delivered, callbacks)
			}
			if len(retained) != 1 || retained[0] != original {
				t.Fatal("restoring the pending batch changed retained flush event arguments")
			}
		})
	}
}

func TestSocketSendDuringHandoffWaitsToEmitFlush(t *testing.T) {
	old := newBindingTestTransport(transports.POLLING)
	old.closingStarted, old.closeResume = make(chan struct{}), make(chan struct{})
	releaseOld := sync.OnceFunc(func() { close(old.closeResume) })
	defer releaseOld()
	s := newBindingTestSocket(old)
	defer s.Close(true)
	candidate := newBindingTestTransport(transports.WEBSOCKET)
	s.MaybeUpgrade(candidate)
	var flushes atomic.Int32
	_ = s.On("flush", func(...any) { flushes.Add(1) })
	upgraded := make(chan struct{})
	go func() { candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE}); close(upgraded) }()
	readinessWait(t, old.closingStarted, "handoff retirement")

	s.Send(strings.NewReader("during handoff"), nil, nil)
	if got := flushes.Load(); got != 0 {
		t.Errorf("flush emitted %d times without an active transport", got)
	}
	releaseOld()
	readinessWait(t, upgraded, "new transport publication")
	if flushes.Load() != 1 || old.sent.Load() != 0 || candidate.sent.Load() != 1 {
		t.Fatalf("flushes=%d old sends=%d new sends=%d", flushes.Load(), old.sent.Load(), candidate.sent.Load())
	}
}

type pausedBindingDrainRegistration struct {
	*bindingTestTransport
	entered, resume chan struct{}
}

func (t *pausedBindingDrainRegistration) On(event types.EventName, listeners ...types.EventListener) error {
	if event == "drain" {
		close(t.entered)
		<-t.resume
	}
	return t.bindingTestTransport.On(event, listeners...)
}

func TestSocketSendDuringBindingWaitsForDrainListener(t *testing.T) {
	s := newBindingTestSocket(newBindingTestTransport(transports.POLLING))
	defer s.Close(true)
	candidate := &pausedBindingDrainRegistration{
		bindingTestTransport: newBindingTestTransport(transports.WEBSOCKET),
		entered:              make(chan struct{}),
		resume:               make(chan struct{}),
	}
	candidate.Prototype(candidate)
	candidate.onSend = func([]*packet.Packet) { candidate.Emit("drain") }
	release := sync.OnceFunc(func() { close(candidate.resume) })
	defer release()
	s.MaybeUpgrade(candidate)
	upgraded := make(chan struct{})
	go func() { candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE}); close(upgraded) }()
	readinessWait(t, candidate.entered, "replacement drain listener registration")

	var callbacks atomic.Int32
	s.Send(strings.NewReader("during registration"), nil, func(transports.Transport) { callbacks.Add(1) })
	if got := candidate.sent.Load(); got != 0 {
		t.Errorf("replacement sent %d packets before the drain listener was installed", got)
	}
	release()
	readinessWait(t, upgraded, "replacement listener publication")
	if candidate.sent.Load() != 1 || callbacks.Load() != 1 {
		t.Fatalf("replacement sends=%d callbacks=%d", candidate.sent.Load(), callbacks.Load())
	}
}

// Transport is an extension interface and may have a non-comparable value.
type nonComparableBindingTransport struct {
	transports.Transport
	marker []byte
}

func TestSocketTransportBindingDoesNotCompareInterfaceValues(t *testing.T) {
	transport := nonComparableBindingTransport{Transport: newBindingTestTransport(transports.POLLING), marker: []byte{1}}
	s := newBindingTestSocket(transport)
	transport.Emit("error", errors.New("active extension error"))
	if s.ReadyState() != "closed" {
		t.Fatal("non-comparable transport error did not close the socket")
	}
}
