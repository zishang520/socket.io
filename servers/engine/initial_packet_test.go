package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	engineparser "github.com/zishang520/socket.io/parsers/engine/v3/parser"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func initialPacketOptions(payload []byte, text bool) *config.ServerOptions {
	opts := config.DefaultServerOptions()
	opts.SetAllowEIO3(true)
	opts.SetPingInterval(time.Hour)
	if text {
		opts.SetInitialPacket(types.NewStringBuffer(payload))
	} else {
		opts.SetInitialPacket(types.NewBytesBuffer(payload))
	}
	return opts
}

func checkInitialPacketFrames(t *testing.T, peer readinessConnection, protocol int, text bool, payload []byte) {
	t.Helper()
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, data, err := peer.ReadMessage()
	if err != nil || kind != websocket.TextMessage || !bytes.HasPrefix(data, []byte(`0{"`)) {
		t.Errorf("first frame is not OPEN: kind=%d bytes=%d error=%v", kind, len(data), err)
		return
	}
	wantKind, want := websocket.BinaryMessage, payload
	if text {
		wantKind, want = websocket.TextMessage, append([]byte{'4'}, payload...)
	} else if protocol == 3 {
		want = append([]byte{4}, payload...)
	}
	kind, data, err = peer.ReadMessage()
	if err != nil || kind != wantKind || !bytes.Equal(data, want) {
		t.Errorf("initial frame=(kind %d, %d bytes, %v), want kind %d and %d identical bytes", kind, len(data), err, wantKind, len(want))
	}
}

func TestInitialPacketSharedAcrossWebSocketConnections(t *testing.T) {
	for _, scenario := range []struct {
		protocol int
		text     bool
		payload  []byte
	}{
		{3, true, []byte("initial: 你好")},
		{3, false, []byte{0, 1, 128, 255}},
		{4, true, []byte("initial: 你好")},
		{4, false, []byte{0, 1, 128, 255}},
		{4, false, bytes.Repeat([]byte{0, 1, 128, 255}, 1<<18)},
	} {
		t.Run(fmt.Sprintf("EIO%d_text=%t_size=%d", scenario.protocol, scenario.text, len(scenario.payload)), func(t *testing.T) {
			opts := initialPacketOptions(scenario.payload, scenario.text)
			// The same configured options must also survive another server's Assign.
			servers := []Server{NewServer(opts), NewServer(opts)}
			for _, server := range servers {
				t.Cleanup(func() { server.Close() })
				network := httptest.NewServer(server)
				t.Cleanup(network.Close)
				var workers sync.WaitGroup
				for range 8 {
					workers.Go(func() {
						peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+fmt.Sprintf("/?EIO=%d&transport=websocket", scenario.protocol), nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer func() { _ = peer.Close() }()
						checkInitialPacketFrames(t, peer, scenario.protocol, scenario.text, scenario.payload)
					})
				}
				workers.Wait()
			}
		})
	}
}

func TestInitialPacketSharedAcrossPollingConnections(t *testing.T) {
	for _, protocol := range []int{3, 4} {
		for _, text := range []bool{false, true} {
			t.Run(fmt.Sprintf("EIO%d_text=%t", protocol, text), func(t *testing.T) {
				payload := []byte("initial polling payload")
				server := NewServer(initialPacketOptions(payload, text))
				t.Cleanup(func() { server.Close() })
				network := httptest.NewServer(server)
				t.Cleanup(network.Close)
				client := network.Client()
				client.Timeout = 5 * time.Second
				var workers sync.WaitGroup
				for range 8 {
					workers.Go(func() {
						parser := engineparser.Parserv4()
						if protocol == 3 {
							parser = engineparser.Parserv3()
						}
						endpoint := network.URL + fmt.Sprintf("/?EIO=%d&transport=polling&b64=1", protocol)
						sid := ""
						for range 2 {
							url := endpoint
							if sid != "" {
								url += "&sid=" + sid
							}
							response, err := client.Get(url)
							if err != nil {
								t.Error(err)
								return
							}
							body, readErr := io.ReadAll(response.Body)
							_ = response.Body.Close()
							packets, err := parser.DecodePayload(types.NewStringBuffer(body))
							if readErr != nil || err != nil {
								t.Errorf("polling response: read=%v decode=%v", readErr, err)
								return
							}
							for _, value := range packets {
								data, err := io.ReadAll(value.Data)
								if err != nil {
									t.Error(err)
									return
								}
								if value.Type == packet.OPEN && sid == "" {
									var opened struct {
										Sid string `json:"sid"`
									}
									if err := json.Unmarshal(data, &opened); err != nil || opened.Sid == "" {
										t.Errorf("invalid OPEN %q: %v", data, err)
										return
									}
									sid = opened.Sid
								} else if value.Type == packet.MESSAGE && sid != "" {
									_, gotText := value.Data.(*types.StringBuffer)
									if !bytes.Equal(data, payload) || gotText != text {
										t.Errorf("initial polling payload=%q text=%v, want text=%v", data, gotText, text)
									}
									return
								} else {
									t.Errorf("unexpected packet %s before initial payload", value.Type)
									return
								}
							}
						}
						t.Error("initial payload was not sent after OPEN")
					})
				}
				workers.Wait()
			})
		}
	}
}

func TestInitialPacketInMemoryReadersPreserveRemainingCursor(t *testing.T) {
	for _, test := range []struct {
		name   string
		reader io.Reader
		text   bool
	}{
		{"string_reader", strings.NewReader("skip-payload"), true},
		{"bytes_reader", bytes.NewReader([]byte("skip-payload")), false},
		{"bytes_buffer", bytes.NewBufferString("skip-payload"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			prefix := make([]byte, 5)
			if _, err := io.ReadFull(test.reader, prefix); err != nil {
				t.Fatal(err)
			}
			opts := config.DefaultServerOptions()
			opts.SetInitialPacket(test.reader)
			opts.SetPingInterval(time.Hour)
			server := NewServer(opts)
			t.Cleanup(func() { server.Close() })
			network := httptest.NewServer(server)
			t.Cleanup(network.Close)
			var workers sync.WaitGroup
			for range 8 {
				workers.Go(func() {
					peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = peer.Close() }()
					checkInitialPacketFrames(t, peer, 4, test.text, []byte("payload"))
				})
			}
			workers.Wait()
			remaining, err := io.ReadAll(test.reader)
			if err != nil || string(remaining) != "payload" {
				t.Fatalf("configured cursor was consumed: %q %v", remaining, err)
			}
		})
	}
}

func TestInitialPacketSharedAcrossWebTransportConnections(t *testing.T) {
	for _, text := range []bool{false, true} {
		t.Run(fmt.Sprintf("text=%t", text), func(t *testing.T) {
			payload := []byte("initial WebTransport payload")
			opts := initialPacketOptions(payload, text)
			opts.SetTransports(types.NewSet[transports.TransportCtor](WebTransport))
			server := NewServer(opts)
			t.Cleanup(func() { server.Close() })
			var workers sync.WaitGroup
			for range 4 {
				workers.Go(func() {
					peer := readinessWebTransport(t, server)
					readinessWrite(t, peer, "0")
					checkInitialPacketFrames(t, peer, 4, text, payload)
				})
			}
			workers.Wait()
		})
	}
}

type failingInitialPacketSource struct {
	reads, closes atomic.Int32
	err           error
}

func (r *failingInitialPacketSource) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return copy(p, "partial"), r.err
}
func (r *failingInitialPacketSource) Close() error { r.closes.Add(1); return nil }

type initialPacketErrorObserver struct {
	transports.TransportCtor
	errors chan error
}

func (b *initialPacketErrorObserver) New(ctx *types.HttpContext) transports.Transport {
	transport := b.TransportCtor.New(ctx)
	_ = transport.On("error", func(args ...any) { b.errors <- args[0].(error) })
	return transport
}

func TestInitialPacketReadFailureReportedDuringSend(t *testing.T) {
	readErr := errors.New("initial payload failed")
	input := &failingInitialPacketSource{err: readErr}
	opts := config.DefaultServerOptions()
	opts.SetInitialPacket(input)
	observer := &initialPacketErrorObserver{TransportCtor: WebSocket, errors: make(chan error, 4)}
	opts.SetTransports(types.NewSet[transports.TransportCtor](observer))
	server := NewServer(opts)
	t.Cleanup(func() { server.Close() })
	network := httptest.NewServer(server)
	t.Cleanup(network.Close)
	if input.reads.Load() != 0 || input.closes.Load() != 0 {
		t.Fatal("configuration or server construction consumed the source")
	}
	for range 3 {
		peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, data, err := peer.ReadMessage(); err != nil || !bytes.HasPrefix(data, []byte(`0{"`)) {
			_ = peer.Close()
			t.Fatalf("OPEN before failed initial packet: %q %v", data, err)
		}
		_, data, readFailure := peer.ReadMessage()
		_ = peer.Close()
		var timeout net.Error
		if readFailure == nil || (errors.As(readFailure, &timeout) && timeout.Timeout()) {
			t.Fatalf("failed initial packet was sent or connection remained open: %q %v", data, readFailure)
		}
		select {
		case err := <-observer.errors:
			if !errors.Is(err, readErr) {
				t.Fatalf("initial read error was replaced: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("initial read failure was not reported")
		}
	}
	if input.reads.Load() != 3 || input.closes.Load() != 3 {
		t.Fatalf("source was not consumed by each send: reads=%d closes=%d", input.reads.Load(), input.closes.Load())
	}
}
