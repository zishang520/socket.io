package transports

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func BenchmarkTransportSetReadyState(b *testing.B) {
	transport := MakeTransport()

	b.ReportAllocs()
	for b.Loop() {
		transport.SetReadyState("open")
	}
}

func BenchmarkPreparedTransportFrame(b *testing.B) {
	for _, transport := range []struct {
		name    string
		prepare func(*packet.Packet) error
	}{
		{WEBSOCKET, func(p *packet.Packet) error { _, err := websocketPreparedMessage(p); return err }},
		{WEBTRANSPORT, func(p *packet.Packet) error { _, err := webTransportPreparedMessage(p); return err }},
	} {
		for _, mode := range []string{"plain", "cached"} {
			b.Run(transport.name+"/"+mode, func(b *testing.B) {
				frame := types.NewStringBufferString(`42["event","payload"]`)
				if mode == "cached" {
					frame = &cachedPreparedFrameForTransportTest{BufferInterface: frame}
				}
				p := &packet.Packet{
					Type: packet.MESSAGE,
					Data: types.NewStringBufferString(`2["event","payload"]`),
					Options: &packet.Options{
						WsPreEncodedFrame: frame,
					},
				}
				if err := transport.prepare(p); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					if err := transport.prepare(p); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkStreamSendCompletion(b *testing.B) {
	for _, transport := range []struct {
		name string
		send func([]*packet.Packet)
	}{
		{WEBSOCKET, MakeWebSocket().(*websocket).send},
		{WEBTRANSPORT, MakeWebTransport().(*webTransport).send},
	} {
		b.Run(transport.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				transport.send(nil)
			}
		})
	}
}

func BenchmarkJSONPResponseAssembly(b *testing.B) {
	head := "___eio[12]("
	payload := bytes.Repeat([]byte(`"engine.io payload"`), 32)
	foot := ");"

	b.ReportAllocs()
	for b.Loop() {
		response := types.NewStringBuffer(make([]byte, 0, len(head)+len(payload)+len(foot)))
		_, _ = response.WriteString(head)
		_, _ = response.Write(payload)
		_, _ = response.WriteString(foot)
		if response.Len() == 0 {
			b.Fatal("empty JSONP response")
		}
	}
}

func BenchmarkPollingRequestOwnership(b *testing.B) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		b.Run(method, func(b *testing.B) {
			initial := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/?EIO=4", nil))
			p := NewPolling(initial).(*polling)
			p.SetMaxHttpBufferSize(1000)
			b.Cleanup(func() { initial.Flush(); p.OnClose(); p.writeQueue.Close() })
			b.ReportAllocs()
			for b.Loop() {
				ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(method, "/?EIO=4", strings.NewReader("4payload")))
				p.OnRequest(ctx)
				// GET covers registration and finalization only; POST also
				// reads, decodes and writes its response.
				ctx.Flush()
			}
		})
	}
}
