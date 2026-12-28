package engine

import (
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
)

type retiredWriteReader struct {
	reader  io.Reader
	entered chan struct{}
	resume  <-chan struct{}
	once    sync.Once
}

func (r *retiredWriteReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.entered); <-r.resume })
	return r.reader.Read(p)
}

func TestRetiredWebSocketWriteFailureReleasesItsBinding(t *testing.T) {
	opts := config.DefaultServerOptions()
	opts.SetPingInterval(time.Hour)
	server := NewServer(opts)
	network := httptest.NewServer(server)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer func() { release(); server.Close(); network.Close() }()
	connected := make(chan Socket, 1)
	_ = server.Once("connection", func(args ...any) { connected <- args[0].(Socket) })
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, data, err := peer.ReadMessage(); err != nil || !strings.HasPrefix(string(data), `0{"`) {
		t.Fatalf("OPEN=%q error=%v", data, err)
	}
	var conn Socket
	select {
	case conn = <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("WebSocket connection was not published")
	}
	old := conn.Transport()
	raw := conn.Request().Websocket.Load()
	var rawCloses, oldCallbacks, newCallbacks atomic.Int32
	_ = raw.On("close", func(...any) { rawCloses.Add(1) })
	writeFailed := make(chan error, 1)
	_ = raw.On("error", func(args ...any) { writeFailed <- args[0].(error) })
	reader := &retiredWriteReader{reader: strings.NewReader("late write"), entered: make(chan struct{}), resume: resume}
	conn.Send(reader, nil, func(transports.Transport) { oldCallbacks.Add(1) })
	readinessWait(t, reader.entered, "old WebSocket packet encoding")

	candidate := newBindingTestTransport(transports.WEBSOCKET)
	conn.MaybeUpgrade(candidate)
	candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
	if old.ReadyState() != "closed" || conn.Transport() != candidate || conn.ReadyState() != "open" {
		t.Fatal("old WebSocket was not closed during successful handoff")
	}
	conn.Send(strings.NewReader("new batch"), nil, func(transports.Transport) { newCallbacks.Add(1) })

	// EncodePacket resumes only after the actual TCP connection was closed.
	// WriteMessage must report net.ErrClosed as this batch's failure, even
	// though the reader's close classification now suppresses repeated close.
	release()
	select {
	case err := <-writeFailed:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("late write error=%v, want net.ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("late WebSocket write failure was suppressed after transport retirement")
	}
	implementation := conn.(*socket)
	implementation.flushMu.Lock()
	active := implementation.active.Load()
	retired := implementation.retired != nil || implementation.stopRetired != nil
	implementation.flushMu.Unlock()
	if active == nil || retired || old.ListenerCount("error") != 0 || old.ListenerCount("drain") != 0 {
		t.Fatalf("failed retired write retained binding or callbacks: active=%v retired=%v error=%d drain=%d", active != nil, retired, old.ListenerCount("error"), old.ListenerCount("drain"))
	}
	if rawCloses.Load() != 1 || oldCallbacks.Load() != 0 || newCallbacks.Load() != 0 || conn.ReadyState() != "open" {
		t.Fatalf("late write affected current connection: raw closes=%d old callbacks=%d new callbacks=%d state=%s", rawCloses.Load(), oldCallbacks.Load(), newCallbacks.Load(), conn.ReadyState())
	}
	candidate.Emit("drain")
	if oldCallbacks.Load() != 0 || newCallbacks.Load() != 1 {
		t.Fatal("new drain did not retain its own callback batch")
	}
}
