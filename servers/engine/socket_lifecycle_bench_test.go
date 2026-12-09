package engine

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

// Include per-connection listener registration, OPEN JSON encoding, heartbeat
// ownership, and final cleanup, rather than timing an already-bound Socket.
func BenchmarkSocketLifecycle(b *testing.B) {
	for _, upgrade := range []bool{false, true} {
		name := "close"
		if upgrade {
			name = "upgrade_with_pending_write"
		}
		b.Run(name, func(b *testing.B) {
			opts := config.DefaultServerOptions()
			opts.SetPingInterval(time.Hour)
			server := NewServer(opts)
			ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest("GET", "/?EIO=4", nil))
			b.Cleanup(ctx.Flush)
			data := strings.NewReader("pending message")
			callback := func(transports.Transport) {}
			b.ReportAllocs()
			for b.Loop() {
				old := newBindingTestTransport(transports.POLLING)
				socket := NewSocket("benchmark-socket", server, old, ctx, 4)
				old.Emit("drain") // OPEN completed before the optional pending write.
				if upgrade {
					socket.Send(data, nil, callback)
					candidate := newBindingTestTransport(transports.WEBSOCKET)
					socket.MaybeUpgrade(candidate)
					candidate.Emit("packet", &packet.Packet{Type: packet.UPGRADE})
					old.Emit("drain")
				}
				socket.Close(true)
			}
		})
	}
}

func BenchmarkSocketSendDrain(b *testing.B) {
	for _, withCallback := range []bool{false, true} {
		name := "without_callback"
		if withCallback {
			name = "with_callback"
		}
		b.Run(name, func(b *testing.B) {
			transport := &immediateSocketTransport{Transport: transports.MakeTransport()}
			transport.Prototype(transport)
			transport.SetWritable(true)
			s := newBindingTestSocket(transport)
			b.Cleanup(func() { s.Close(true) })
			data := strings.NewReader("payload")
			var callback SendCallback
			if withCallback {
				callback = func(transports.Transport) {}
			}
			b.ReportAllocs()
			for b.Loop() {
				s.Send(data, nil, callback)
			}
		})
	}
}
