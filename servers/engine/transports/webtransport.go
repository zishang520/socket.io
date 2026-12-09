// Package transports implements the WebTransport transport for Engine.IO.
package transports

import (
	"errors"
	"net"
	"sync/atomic"
	"time"

	wt "github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/log"
	"github.com/zishang520/socket.io/v3/pkg/queue"
	"github.com/zishang520/socket.io/v3/pkg/slices"
	"github.com/zishang520/socket.io/v3/pkg/types"
	"github.com/zishang520/socket.io/v3/pkg/webtransport"
)

var wtLog = log.NewLog("engine:webtransport")

type webTransportPreparedFrame interface {
	PreparedWebTransportFrame(func(types.BufferInterface) (any, error)) (any, error)
}

type webTransport struct {
	Transport

	idleTimeout time.Duration

	session     *types.WebTransportConn
	writeQueue  *queue.Queue
	initialized atomic.Bool
}

// WebTransport transport
func MakeWebTransport() WebTransport {
	w := &webTransport{Transport: MakeTransport()}

	w.Prototype(w)

	return w
}

func NewWebTransport(ctx *types.HttpContext) WebTransport {
	w := MakeWebTransport()

	w.Construct(ctx)

	return w
}

func (w *webTransport) Construct(ctx *types.HttpContext) {
	w.Transport.Construct(ctx)

	w.idleTimeout = time.Duration(ctx.IdleTimeout.Load())
	w.session = ctx.WebTransport.Load()
	w.writeQueue = queue.New()

	_ = w.session.On("error", func(errs ...any) {
		w.OnError("webtransport error", slices.TryGetAny[error](errs, 0))
	})
	_ = w.session.Once("close", func(...any) {
		w.OnClose()
	})

	w.SetWritable(true)
	w.SetPerMessageDeflate(nil)
}

// Init starts reading once the transport's listeners are ready.
func (w *webTransport) Init() {
	if !w.initialized.CompareAndSwap(false, true) {
		return
	}
	if state := w.ReadyState(); state == "closing" || state == "closed" {
		return
	}
	go w.message()
}

// Transport name
func (w *webTransport) Name() string {
	return WEBTRANSPORT
}

// Advertise upgrade support.
func (w *webTransport) HandlesUpgrades() bool {
	return true
}

func (w *webTransport) onReadError(err error) {
	sessionErr, sessionClosed := errors.AsType[*wt.SessionError](err)
	if (sessionClosed && sessionErr.ErrorCode == 0) || webtransport.IsUnexpectedCloseError(err) || errors.Is(err, net.ErrClosed) {
		return
	}
	w.session.Emit("error", err)
}

// Receiving Messages
func (w *webTransport) message() {
	// The reader owns its terminal close notification. Error listeners may
	// already have closed the transport before this final cleanup.
	defer func() {
		if !w.writeQueue.IsShuttingDown() {
			w.session.Emit("close")
		}
	}()

	for {
		if w.idleTimeout > 0 {
			_ = w.session.SetReadDeadline(time.Now().Add(w.idleTimeout))
		}
		mt, message, err := w.session.NextReader()
		if err != nil {
			w.onReadError(err)
			return
		}

		var data types.BufferInterface
		if mt == webtransport.TextMessage {
			data = types.NewStringBuffer(nil)
		} else {
			data = types.NewBytesBuffer(nil)
		}
		if _, err := data.ReadFrom(message); err != nil {
			w.onReadError(err)
			return
		}
		if log.DEBUG.Load() {
			wtLog.Debug(`webTransport received "%s"`, data)
		}
		w.OnData(data)
	}
}

// Writes a packet payload.
func (w *webTransport) Send(packets []*packet.Packet) {
	w.SetWritable(false)
	w.writeQueue.Enqueue(func() { w.send(packets) })
}

// send runs exclusively on writeQueue, including its completion events.
func (w *webTransport) send(packets []*packet.Packet) {
	for _, packet := range packets {
		var err error
		if options := packet.Options; options != nil && options.WsPreEncodedFrame != nil && w.PerMessageDeflate() == nil {
			var prepared *webtransport.PreparedMessage
			prepared, err = webTransportPreparedMessage(packet)
			if err == nil {
				err = w.session.WritePreparedMessage(prepared)
			}
		} else {
			var data types.BufferInterface
			data, err = w.Parser().EncodePacket(packet, w.SupportsBinary())
			if err == nil {
				err = w.write(data)
			}
		}
		if err != nil {
			wtLog.Debug(`Send Error "%s"`, err.Error())
			w.session.Emit("error", err)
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

func buildWTBinaryFrame(data types.BufferInterface) (any, error) {
	return webtransport.NewPreparedMessage(webtransport.BinaryMessage, data.Bytes())
}

func buildWTTextFrame(data types.BufferInterface) (any, error) {
	return webtransport.NewPreparedMessage(webtransport.TextMessage, data.Bytes())
}

func webTransportPreparedMessage(packet *packet.Packet) (*webtransport.PreparedMessage, error) {
	frame := packet.Options.WsPreEncodedFrame
	messageType := webtransport.BinaryMessage
	if isStringBuffer(frame) || isStringBuffer(packet.Data) {
		messageType = webtransport.TextMessage
	}

	if cached, ok := frame.(webTransportPreparedFrame); ok {
		build := buildWTBinaryFrame
		if messageType == webtransport.TextMessage {
			build = buildWTTextFrame
		}
		prepared, err := cached.PreparedWebTransportFrame(build)
		if err != nil {
			return nil, err
		}
		pm, ok := prepared.(*webtransport.PreparedMessage)
		if !ok {
			return nil, errors.New("webtransport prepared frame cache returned unexpected type")
		}
		return pm, nil
	}

	return webtransport.NewPreparedMessage(messageType, frame.Bytes())
}

func (w *webTransport) write(data types.BufferInterface) error {
	if log.DEBUG.Load() {
		wtLog.Debug(`writing %s`, data)
	}

	mt := webtransport.BinaryMessage
	if isStringBuffer(data) {
		mt = webtransport.TextMessage
	}
	// EncodePacket has already consumed the caller's reader into this buffer.
	return w.session.WriteMessage(mt, data.Bytes())
}

// OnClose releases the write queue and session even when a stream closure
// bypasses DoClose.
func (w *webTransport) OnClose() {
	w.writeQueue.TryClose()
	w.Transport.OnClose()
	w.SetWritable(false)
	// OnClose also handles the wrapper's close event; release its connection
	// directly instead of recursively publishing that event again.
	_ = w.session.Conn.CloseWithError(0, "")
}

// Closes the transport.
func (w *webTransport) DoClose(fn types.Callable) {
	wtLog.Debug(`closing WebTransport session`)
	w.SetWritable(false)
	w.writeQueue.TryClose()
	defer func() { _ = w.session.CloseWithError(0, "") }()
	if fn != nil {
		fn()
	}
}
