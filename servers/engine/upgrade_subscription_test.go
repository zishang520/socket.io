package engine

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type pausedUpgradePacketSubscription struct {
	*bindingTestTransport
	registered chan struct{}
	resume     <-chan struct{}
	paused     atomic.Bool
}

func (t *pausedUpgradePacketSubscription) On(event types.EventName, listeners ...types.EventListener) error {
	err := t.Transport.On(event, listeners...)
	if event == "packet" && t.paused.CompareAndSwap(false, true) {
		close(t.registered)
		<-t.resume
	}
	return err
}

func TestUpgradeSuccessCleansLateCandidateSubscriptions(t *testing.T) {
	s := newBindingTestSocket(newBindingTestTransport(transports.POLLING))
	defer s.Close(true)
	resume, returned := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	candidate := &pausedUpgradePacketSubscription{bindingTestTransport: newBindingTestTransport(transports.WEBSOCKET), registered: make(chan struct{}), resume: resume}
	candidate.Prototype(candidate)
	go func() { s.MaybeUpgrade(candidate); close(returned) }()
	readinessWait(t, candidate.registered, "candidate packet subscription")
	// A custom reader may deliver UPGRADE while MaybeUpgrade is still
	// registering its other listeners. The active binding is installed first.
	candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
	if !s.Upgraded() || s.Transport() != candidate {
		t.Fatal("upgrade did not finish during listener registration")
	}
	release()
	readinessWait(t, returned, "late candidate registration cleanup")
	for _, event := range []types.EventName{"packet", "error", "close"} {
		if count := candidate.ListenerCount(event); count != 1 {
			t.Errorf("successful upgrade retained %d %q listeners, want one active listener", count, event)
		}
	}
	if count := s.ListenerCount("close"); count != 0 {
		t.Errorf("successful upgrade retained %d Socket close subscriptions", count)
	}
	s.Close(true)
	for _, event := range []types.EventName{"ready", "packet", "drain", "error", "close"} {
		if count := candidate.ListenerCount(event); count != 0 {
			t.Errorf("closed candidate retained %d %q listeners", count, event)
		}
	}
}

func TestUpgradeTimeoutCleanupPreservesNextCandidate(t *testing.T) {
	s := newBindingTestSocket(newBindingTestTransport(transports.POLLING))
	defer s.Close(true)
	s.server.Opts().SetUpgradeTimeout(10 * time.Millisecond)
	resume, expired, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	first := &pausedUpgradePacketSubscription{bindingTestTransport: newBindingTestTransport(transports.WEBSOCKET), registered: make(chan struct{}), resume: resume}
	first.Prototype(first)
	_ = first.Once("close", func(...any) { close(expired) })
	go func() { s.MaybeUpgrade(first); close(returned) }()
	readinessWait(t, first.registered, "first candidate subscription")
	readinessWait(t, expired, "first candidate timeout")
	if s.Upgrading() {
		t.Fatal("expired upgrade was not released")
	}
	s.server.Opts().SetUpgradeTimeout(time.Hour)
	second := newBindingTestTransport(transports.WEBSOCKET)
	defer second.Close()
	s.MaybeUpgrade(second)
	if second.ListenerCount("packet") != 1 || !s.Upgrading() {
		t.Fatal("second candidate did not register")
	}
	release()
	readinessWait(t, returned, "late first candidate registration cleanup")
	if count := s.ListenerCount("close"); count != 1 {
		t.Fatalf("pending second candidate retained %d close subscriptions, want 1", count)
	}
	s.Close(true)
	if second.ReadyState() != "closed" {
		t.Fatalf("socket closed but second candidate remains %q", second.ReadyState())
	}
	if count := s.ListenerCount("close"); count != 0 {
		t.Fatalf("closed Socket retained %d upgrade close subscriptions", count)
	}
}

func TestUpgradeCompletionRemovesSocketCloseSubscription(t *testing.T) {
	for _, outcome := range []string{"success", "error", "invalid_packet", "timeout", "socket_close"} {
		t.Run(outcome, func(t *testing.T) {
			s := newBindingTestSocket(newBindingTestTransport(transports.POLLING))
			defer s.Close(true)
			candidate := newBindingTestTransport(transports.WEBSOCKET)
			defer candidate.Close()
			closed := make(chan struct{})
			_ = candidate.Once("close", func(...any) { close(closed) })
			if outcome == "timeout" {
				s.server.Opts().SetUpgradeTimeout(10 * time.Millisecond)
			}
			s.MaybeUpgrade(candidate)
			if count := s.ListenerCount("close"); count != 1 {
				t.Fatalf("pending upgrade close subscriptions=%d, want 1", count)
			}
			switch outcome {
			case "success":
				candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
			case "error":
				candidate.Emit("error", errors.New("candidate failed"))
			case "invalid_packet":
				candidate.Emit("packet", &packet.Packet{Type: packet.MESSAGE})
			case "timeout":
				readinessWait(t, closed, "candidate timeout")
			case "socket_close":
				s.Close(true)
			}
			if count := s.ListenerCount("close"); count != 0 {
				t.Fatalf("completed upgrade retained %d close subscriptions", count)
			}
		})
	}
}
