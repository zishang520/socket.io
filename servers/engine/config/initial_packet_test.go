package config

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/parsers/engine/v3/parser"
)

type initialPacketSource struct {
	reads  atomic.Int32
	closes atomic.Int32
	err    error
}

func (r *initialPacketSource) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return copy(p, "partial"), r.err
}
func (r *initialPacketSource) Close() error {
	r.closes.Add(1)
	return errors.New("close error remains ignored")
}

func TestInitialPacketDefersConsumptionUntilEncoding(t *testing.T) {
	readErr := errors.New("initial packet read failed")
	input := &initialPacketSource{err: readErr}
	opts := DefaultServerOptions()
	opts.SetInitialPacket(input)
	copied := DefaultServerOptions()
	copied.Assign(opts)
	copied.Assign(copied)
	if opts.InitialPacket() != input || copied.InitialPacket() != input || opts.GetRawInitialPacket().Get() != input {
		t.Fatal("configuration replaced the supplied reader")
	}
	if input.reads.Load() != 0 || input.closes.Load() != 0 {
		t.Fatal("configuration consumed or closed the source")
	}
	encoded, err := parser.Parserv4().EncodePacket(&packet.Packet{Type: packet.MESSAGE, Data: copied.InitialPacket()}, true)
	if encoded != nil || !errors.Is(err, readErr) {
		t.Fatalf("failed source encoded as a successful packet: data=%v error=%v", encoded, err)
	}
	if input.reads.Load() != 1 || input.closes.Load() != 1 {
		t.Fatal("encoding did not consume and close the source once")
	}
	success := &initialPacketSource{err: io.EOF}
	opts.SetInitialPacket(success)
	encoded, err = parser.Parserv4().EncodePacket(&packet.Packet{Type: packet.MESSAGE, Data: opts.InitialPacket()}, true)
	if err != nil || string(encoded.Bytes()) != "partial" || success.closes.Load() != 1 {
		t.Fatalf("Close error changed a successful payload: %v %v closes=%d", encoded, err, success.closes.Load())
	}
}

type initialPacketOverride struct {
	*ServerOptions
	calls int
}

func (o *initialPacketOverride) InitialPacket() io.Reader {
	o.calls++
	return strings.NewReader("override")
}

func TestInitialPacketAssignPreservesOverrideAndNil(t *testing.T) {
	input := &initialPacketOverride{ServerOptions: DefaultServerOptions()}
	input.SetInitialPacket(strings.NewReader("underlying"))
	opts := DefaultServerOptions()
	opts.Assign(input)
	reader := opts.InitialPacket()
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != "override" || input.calls != 1 {
		t.Fatalf("override calls=%d payload=%q error=%v", input.calls, data, err)
	}
	opts.Assign(DefaultServerOptions())
	if opts.InitialPacket() != reader {
		t.Fatal("unset source replaced the configured initial packet")
	}
	explicitNil := DefaultServerOptions()
	explicitNil.SetInitialPacket(nil)
	opts.Assign(explicitNil)
	if raw := opts.GetRawInitialPacket(); raw == nil || !raw.IsPresent() || raw.Get() != nil || opts.InitialPacket() != nil {
		t.Fatal("explicit nil initial packet lost its Optional presence")
	}
}

func BenchmarkInitialPacketSetup(b *testing.B) {
	payload := bytes.Repeat([]byte{'a'}, 1<<20)
	text := string(payload)
	for _, kind := range []string{"text", "binary"} {
		b.Run(kind, func(b *testing.B) {
			configured := DefaultServerOptions()
			if kind == "text" {
				configured.SetInitialPacket(strings.NewReader(text))
			} else {
				configured.SetInitialPacket(bytes.NewReader(payload))
			}
			for _, op := range []string{"set", "assign"} {
				b.Run(op, func(b *testing.B) {
					options := DefaultServerOptions()
					b.ReportAllocs()
					for b.Loop() {
						if op == "assign" {
							options.Assign(configured)
						} else if kind == "text" {
							options.SetInitialPacket(strings.NewReader(text))
						} else {
							options.SetInitialPacket(bytes.NewReader(payload))
						}
					}
				})
			}
		})
	}
}
