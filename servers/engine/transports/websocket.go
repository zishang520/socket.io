// Package transports implements the WebSocket transport for Engine.IO.
package transports

import (
	"errors"
	"net"
	"sync/atomic"
	"time"

	ws "github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/log"
	"github.com/zishang520/socket.io/v3/pkg/queue"
	"github.com/zishang520/socket.io/v3/pkg/slices"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

var wsLog = log.NewLog("engine:ws")

type webSocketPreparedFrame interface {
	PreparedWebSocketFrame(func(types.BufferInterface) (any, error)) (any, error)
}

type websocket struct {
	Transport

	idleTimeout time.Duration

	socket      *types.WebSocketConn
	writeQueue  *queue.Queue
	initialized atomic.Bool
}

// WebSocket transport
func MakeWebSocket() Websocket {
	w := &websocket{Transport: MakeTransport()}

	w.Prototype(w)

	return w
}

func NewWebSocket(ctx *types.HttpContext) Websocket {
	w := MakeWebSocket()

	w.Construct(ctx)

	return w
}

func (w *websocket) Construct(ctx *types.HttpContext) {
	w.Transport.Construct(ctx)

	w.idleTimeout = time.Duration(ctx.IdleTimeout.Load())
	w.socket = ctx.Websocket.Load()
	w.writeQueue = queue.New()

	_ = w.socket.On("error", func(errs ...any) {
		w.OnError("websocket error", slices.TryGetAny[error](errs, 0))
	})
	_ = w.socket.Once("close", func(...any) {
		w.OnClose()
	})

	w.SetWritable(true)
	w.SetPerMessageDeflate(nil)
}

// Init starts reading once the transport's listeners are ready.
func (w *websocket) Init() {
	if !w.initialized.CompareAndSwap(false, true) {
		return
	}
	if state := w.ReadyState(); state == "closing" || state == "closed" {
		return
	}
	go w.message()
}

// Transport name
func (w *websocket) Name() string {
	return WEBSOCKET
}

// Advertise upgrade support.
func (w *websocket) HandlesUpgrades() bool {
	return true
}

func (w *websocket) onReadError(err error) {
	if !ws.IsUnexpectedCloseError(err) && !errors.Is(err, net.ErrClosed) {
		w.socket.Emit("error", err)
	}
}

// Receiving Messages
func (w *websocket) message() {
	// The reader owns its terminal close notification. Error listeners may
	// already have closed the transport before this final cleanup.
	defer func() {
		if !w.writeQueue.IsShuttingDown() {
			w.socket.Emit("close")
		}
	}()

	for {
		if w.idleTimeout > 0 {
			_ = w.socket.SetReadDeadline(time.Now().Add(w.idleTimeout))
		}
		mt, message, err := w.socket.NextReader()
		if err != nil {
			w.onReadError(err)
			return
		}

		var data types.BufferInterface
		if mt == ws.TextMessage {
			data = types.NewStringBuffer(nil)
		} else {
			data = types.NewBytesBuffer(nil)
		}
		if _, err := data.ReadFrom(message); err != nil {
			w.onReadError(err)
			return
		}
		if log.DEBUG.Load() {
			wsLog.Debug(`websocket received "%s"`, data)
		}
		w.OnData(data)
	}
}

// Writes a packet payload.
func (w *websocket) Send(packets []*packet.Packet) {
	w.SetWritable(false)
	w.writeQueue.Enqueue(func() { w.send(packets) })
}

// send runs exclusively on writeQueue, including its completion events.
func (w *websocket) send(packets []*packet.Packet) {
	for _, packet := range packets {
		options := packet.Options
		var err error
		if options != nil && options.WsPreEncodedFrame != nil && w.PerMessageDeflate() == nil {
			var prepared *ws.PreparedMessage
			prepared, err = websocketPreparedMessage(packet)
			if err == nil {
				err = w.socket.WritePreparedMessage(prepared)
			}
		} else {
			var data types.BufferInterface
			data, err = w.Parser().EncodePacket(packet, w.SupportsBinary())
			if err == nil {
				compress := options == nil || options.Compress == nil || *options.Compress
				err = w.write(data, compress)
			}
		}
		if err != nil {
			wsLog.Debug(`Send Error "%s"`, err.Error())
			w.socket.Emit("error", err)
			return
		}
	}
	w.Emit("drain")
	// Drain listeners may close the transport synchronously.
	if state := w.ReadyState(); state == "closing" || state == "closed" {
		return
	}
	w.SetWritable(true)
	// Closing may race completion after the first state check.
	if state := w.ReadyState(); state == "closing" || state == "closed" {
		w.SetWritable(false)
		return
	}
	w.Emit("ready")
}

func buildWSBinaryFrame(data types.BufferInterface) (any, error) {
	return ws.NewPreparedMessage(ws.BinaryMessage, data.Bytes())
}

func buildWSTextFrame(data types.BufferInterface) (any, error) {
	return ws.NewPreparedMessage(ws.TextMessage, data.Bytes())
}

func websocketPreparedMessage(packet *packet.Packet) (*ws.PreparedMessage, error) {
	frame := packet.Options.WsPreEncodedFrame
	messageType := ws.BinaryMessage
	if isStringBuffer(frame) || isStringBuffer(packet.Data) {
		messageType = ws.TextMessage
	}

	if cached, ok := frame.(webSocketPreparedFrame); ok {
		build := buildWSBinaryFrame
		if messageType == ws.TextMessage {
			build = buildWSTextFrame
		}
		prepared, err := cached.PreparedWebSocketFrame(build)
		if err != nil {
			return nil, err
		}
		pm, ok := prepared.(*ws.PreparedMessage)
		if !ok {
			return nil, errors.New("websocket prepared frame cache returned unexpected type")
		}
		return pm, nil
	}

	return ws.NewPreparedMessage(messageType, frame.Bytes())
}

func isStringBuffer(data any) bool {
	_, ok := data.(*types.StringBuffer)
	return ok
}

func (w *websocket) write(data types.BufferInterface, compress bool) error {
	deflate := w.PerMessageDeflate()
	if deflate != nil && data.Len() < deflate.Threshold {
		compress = false
	}
	if log.DEBUG.Load() {
		wsLog.Debug(`writing %#v`, data)
	}

	w.socket.EnableWriteCompression(compress)
	mt := ws.BinaryMessage
	if isStringBuffer(data) {
		mt = ws.TextMessage
	}
	// EncodePacket has already consumed the caller's reader into this buffer.
	return w.socket.WriteMessage(mt, data.Bytes())
}

// OnClose releases the write queue and hijacked connection for every close path,
// including peer/error closes that bypass DoClose after the state becomes closed.
func (w *websocket) OnClose() {
	w.writeQueue.TryClose()
	w.Transport.OnClose()
	w.SetWritable(false)
	_ = w.socket.Conn.Close()
}

// Closes the transport.
func (w *websocket) DoClose(fn types.Callable) {
	wsLog.Debug(`closing`)
	w.SetWritable(false)
	w.writeQueue.TryClose()
	defer func() { _ = w.socket.Close() }()
	if fn != nil {
		fn()
	}
}
