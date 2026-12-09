// Package engine implements the Engine.IO socket, which manages client connections, transport upgrades, and protocol state.
package engine

import (
	"bytes"
	"encoding/json"
	"io"
	stdslices "slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/servers/engine/v3/errors"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/log"
	"github.com/zishang520/socket.io/v3/pkg/slices"
	"github.com/zishang520/socket.io/v3/pkg/types"
	"github.com/zishang520/socket.io/v3/pkg/utils"
)

var socketLog = log.NewLog("engine:socket")

const (
	// DefaultUpgradeCheckInterval is the interval between upgrade readiness checks during transport upgrade.
	DefaultUpgradeCheckInterval = 100 * time.Millisecond
)

const (
	upgradeIdle = iota
	upgradePending
	upgradeComplete
)

type openPacket struct {
	MaxPayload   int64    `json:"maxPayload"`
	PingInterval int64    `json:"pingInterval"`
	PingTimeout  int64    `json:"pingTimeout"`
	Sid          string   `json:"sid"`
	Upgrades     []string `json:"upgrades"`
}

type socket struct {
	types.EventEmitter

	// The revision of the protocol:
	//
	// - 3rd is used in Engine.IO v3 / Socket.IO v2
	// - 4th is used in Engine.IO v4 and above / Socket.IO v3 and above
	//
	// It is found in the `EIO` query parameters of the HTTP requests.
	//
	// See: https://github.com/socketio/engine.io-protocol
	protocol int
	// A reference to the first HTTP request of the session
	//
	// TODO for the next major release: remove it
	request *types.HttpContext
	// The IP address of the client.
	remoteAddress string

	// The current state of the socket.
	readyState types.Atomic[string]
	// Init claims heartbeat activation once, independently of transport upgrades.
	initialized atomic.Bool
	// The current low-level transport.
	transport atomic.Pointer[transports.Transport]
	// Unique attachment pointer; avoids comparing non-comparable Transport values.
	active atomic.Pointer[transports.Transport]

	// This is the session identifier that the client will use in the subsequent HTTP requests. It must not be shared with
	// others parties, as it might lead to session hijacking.
	id                string
	server            BaseServer
	upgradeState      atomic.Uint32
	writeBuffer       []*packet.Packet
	pendingCallbacks  []SendCallback
	sentCallbackFn    *[][]SendCallback
	stopControl       types.Callable
	stopWrites        types.Callable
	retiredCleanups   map[*transports.Transport]func() types.Callable
	pingTimeoutTimer  atomic.Pointer[utils.Timer]
	pingIntervalTimer atomic.Pointer[utils.Timer]

	flushMu  sync.Mutex
	flushing bool
}

func (s *socket) Protocol() int {
	return s.protocol
}

func (s *socket) Upgraded() bool {
	return s.upgradeState.Load() == upgradeComplete
}

func (s *socket) Upgrading() bool {
	return s.upgradeState.Load() == upgradePending
}

func (s *socket) Id() string {
	return s.id
}

func (s *socket) RemoteAddress() string {
	return s.remoteAddress
}

func (s *socket) Request() *types.HttpContext {
	return s.request
}

func (s *socket) Transport() transports.Transport {
	if v := s.transport.Load(); v != nil {
		return *v
	}
	return nil
}

func (s *socket) Server() BaseServer {
	return s.server
}

func (s *socket) ReadyState() string {
	return s.readyState.Load()
}

func (s *socket) SetReadyState(state string) {
	if log.DEBUG.Load() {
		socketLog.Debug("readyState updated from %s to %s", s.ReadyState(), state)
	}

	s.readyState.Store(state)
}

// Client class.
func MakeSocket() Socket {
	s := &socket{EventEmitter: types.NewEventEmitter()}
	s.readyState.Store("opening")

	return s
}

// Client class.
func NewSocket(id string, server BaseServer, transport transports.Transport, ctx *types.HttpContext, protocol int) Socket {
	s := MakeSocket()

	s.Construct(id, server, transport, ctx, protocol)

	return s
}

func (s *socket) Construct(id string, server BaseServer, transport transports.Transport, ctx *types.HttpContext, protocol int) {
	s.id = id
	s.server = server
	s.request = ctx
	s.protocol = protocol

	// Cache IP since it might not be in the req later
	wtConn, wsConn := ctx.WebTransport.Load(), ctx.Websocket.Load()
	if wtConn != nil {
		s.remoteAddress = wtConn.RemoteAddr().String()
	} else if wsConn != nil && wsConn.Conn != nil {
		s.remoteAddress = wsConn.RemoteAddr().String()
	} else {
		s.remoteAddress = ctx.Request().RemoteAddr
	}

	s.setTransport(transport)
	// Initialization can lose to a transport error or its startup deadline.
	if !s.readyState.CompareAndSwap("opening", "open") {
		return
	}

	// sends an `open` packet
	s.Transport().SetSid(s.id)

	opts := s.server.Opts()
	// openPacket contains only integers, strings and string slices.
	data, _ := json.Marshal(openPacket{
		Sid:          s.id,
		Upgrades:     s.getAvailableUpgrades(),
		PingInterval: opts.PingInterval().Milliseconds(),
		PingTimeout:  opts.PingTimeout().Milliseconds(),
		MaxPayload:   opts.MaxHttpBufferSize(),
	})

	s.sendPacket(
		packet.OPEN,
		types.NewStringBuffer(data),
		nil, nil,
	)

	if i := opts.InitialPacket(); i != nil {
		// In-memory payloads keep their configured content across connections.
		// Other readers retain their normal consumption and close semantics.
		switch source := i.(type) {
		case *types.StringBuffer:
			i = types.NewStringBuffer(source.Bytes())
		case *types.BytesBuffer:
			i = bytes.NewReader(source.Bytes())
		case *bytes.Buffer:
			i = bytes.NewReader(source.Bytes())
		case *strings.Reader:
			cursor := *source
			i = &cursor
		case *bytes.Reader:
			cursor := *source
			i = &cursor
		}
		s.sendPacket(packet.MESSAGE, i, nil, nil)
	}

	if s.ReadyState() != "open" {
		return
	}
	s.Emit("open")
	if wsConn == nil && wtConn == nil {
		s.Init()
	}
}

// Init activates heartbeats after construction and connection initialization.
// Repeated calls have no effect, including after a transport upgrade.
func (s *socket) Init() {
	if !s.initialized.CompareAndSwap(false, true) || s.ReadyState() == "closed" {
		return
	}
	if s.protocol == 3 {
		// in protocol v3, the client sends a ping, and the server answers with a pong
		s.resetPingTimeout()
	} else {
		// in protocol v4, the server sends a ping, and the client answers with a pong
		s.schedulePing()
	}
}

// Called upon transport packet.
func (s *socket) onPacket(ref *transports.Transport, data *packet.Packet) {
	if data == nil {
		socketLog.Debug("packet received nil")
		return
	}

	if s.active.Load() != ref || s.ReadyState() != "open" {
		socketLog.Debug("packet received with closed socket")
		return
	}

	// export packet event
	if log.DEBUG.Load() {
		socketLog.Debug(`received packet %s`, data.Type)
	}
	s.Emit("packet", data)

	switch data.Type {
	case packet.PING:
		if (*ref).Protocol() != 3 {
			s.onError(ref, errors.ErrInvalidHeartbeat)
			return
		}
		socketLog.Debug("got ping")
		if timer := s.pingTimeoutTimer.Load(); timer != nil {
			timer.Refresh()
		}
		s.sendPacket(packet.PONG, nil, nil, nil)
		s.Emit("heartbeat")
	case packet.PONG:
		if (*ref).Protocol() == 3 {
			s.onError(ref, errors.ErrInvalidHeartbeat)
			return
		}
		socketLog.Debug("got pong")
		utils.ClearTimeout(s.pingTimeoutTimer.Load())
		if timer := s.pingIntervalTimer.Load(); timer != nil {
			timer.Refresh()
		}
		s.Emit("heartbeat")
	case packet.ERROR:
		s.onClose(ref, "parse error")
	case packet.MESSAGE:
		s.Emit("data", data.Data)
		s.Emit("message", data.Data)
	}
}

// Called upon transport error.
func (s *socket) onError(ref *transports.Transport, err error) {
	socketLog.Debug("transport error %v", err)
	if !s.onClose(ref, "transport error", err) {
		// A failed write on a retired transport cancels only its callbacks.
		s.flushMu.Lock()
		var stop types.Callable
		if s.active.Load() != ref {
			stop = s.popRetiredCleanupLocked(ref)
		}
		s.flushMu.Unlock()
		if stop != nil {
			stop()
		}
	}
}

// Pings client every `this.pingInterval` and expects response
// within `this.pingTimeout` or closes connection.
func (s *socket) schedulePing() {
	timer := utils.SetTimeout(func() {
		if s.ReadyState() == "closed" {
			return
		}
		if log.DEBUG.Load() {
			socketLog.Debug("writing ping packet - expecting pong within %dms", s.server.Opts().PingTimeout().Milliseconds())
		}
		// A peer can answer before the synchronous send listeners return.
		// Publish the timeout first so that PONG cancels this ping's deadline.
		s.resetPingTimeout()
		s.sendPacket(packet.PING, nil, nil, nil)
	}, s.server.Opts().PingInterval())
	s.pingIntervalTimer.Store(timer)
	// A close may have cleared the old timer before this one was published.
	if s.ReadyState() == "closed" {
		utils.ClearTimeout(timer)
	}
}

// Resets ping timeout.
func (s *socket) resetPingTimeout() {
	utils.ClearTimeout(s.pingTimeoutTimer.Load())
	if s.ReadyState() == "closed" {
		return
	}
	duration := s.server.Opts().PingTimeout()
	if s.protocol == 3 {
		duration += s.server.Opts().PingInterval()
	}
	timer := utils.SetTimeout(func() {
		if s.ReadyState() == "closed" {
			return
		}
		s.OnClose("ping timeout")
	}, duration)
	s.pingTimeoutTimer.Store(timer)
	if s.ReadyState() == "closed" {
		utils.ClearTimeout(timer)
	}
}

// Attaches handlers for the given transport.
func (s *socket) setTransport(transport transports.Transport) bool {
	ref := &transport
	var callbackBatches [][]SendCallback

	onError := func(err ...any) {
		s.onError(ref, slices.TryGetAny[error](err, 0))
	}
	onReady := func(...any) {
		if s.active.Load() == ref {
			s.flush(false)
		}
	}
	onPacket := func(packets ...any) {
		s.onPacket(ref, slices.TryGetAny[*packet.Packet](packets, 0))
	}
	onClose := func(...any) { s.onClose(ref, "transport close") }
	onDrain := func(...any) {
		s.flushMu.Lock()
		if len(callbackBatches) == 0 {
			s.flushMu.Unlock()
			return
		}
		callbacks := callbackBatches[0]
		callbackBatches[0] = nil
		if len(callbackBatches) == 1 {
			callbackBatches = callbackBatches[:0]
		} else {
			callbackBatches = callbackBatches[1:]
		}
		var stop types.Callable
		if len(callbackBatches) == 0 && s.active.Load() != ref {
			stop = s.popRetiredCleanupLocked(ref)
		}
		s.flushMu.Unlock()
		if stop != nil {
			stop()
		}
		socketLog.Debug("executing batch send callback")
		for _, fn := range callbacks {
			fn(transport)
		}
	}

	s.flushMu.Lock()
	s.transport.Store(ref)
	s.active.Store(ref)
	s.sentCallbackFn = &callbackBatches
	s.stopControl = nil
	s.stopWrites = nil
	s.flushMu.Unlock()

	_ = transport.On("error", onError)
	_ = transport.On("drain", onDrain)
	stopWrites := func() {
		transport.RemoveListener("error", onError)
		transport.RemoveListener("drain", onDrain)
	}
	_ = transport.On("ready", onReady)
	_ = transport.On("packet", onPacket)
	_ = transport.On("close", onClose)
	stopControl := func() {
		transport.RemoveListener("ready", onReady)
		transport.RemoveListener("packet", onPacket)
		transport.RemoveListener("close", onClose)
	}
	// Publish both lifetimes together. Closing or retirement can finish while
	// an extension is still registering listeners; those registrations stop here.
	s.flushMu.Lock()
	if s.active.Load() == ref && s.ReadyState() != "closed" {
		s.stopControl, s.stopWrites = stopControl, stopWrites
		s.flushMu.Unlock()
	} else {
		s.flushMu.Unlock()
		stopControl()
		stopWrites()
	}
	// The candidate may have closed after upgrade listeners were removed and
	// before its active listeners were registered.
	if state := transport.ReadyState(); state == "closing" || state == "closed" {
		s.onClose(ref, "transport close")
	}
	// Closing can finish before the listener cleanup is published.
	if s.ReadyState() == "closed" {
		s.clearTransport()
		return false
	}
	return true
}

// Called with flushMu held; unsubscribe outside the lock.
func (s *socket) popRetiredCleanupLocked(ref *transports.Transport) types.Callable {
	if fn := s.retiredCleanups[ref]; fn != nil {
		delete(s.retiredCleanups, ref)
		return fn()
	}
	return nil
}

// Upgrades socket to the given transport
func (s *socket) MaybeUpgrade(transport transports.Transport) {
	if s.ReadyState() == "closed" || !s.upgradeState.CompareAndSwap(upgradeIdle, upgradePending) {
		transport.Close()
		return
	}
	if log.DEBUG.Load() {
		socketLog.Debug(`might upgrade socket transport from "%s" to "%s"`, s.Transport().Name(), transport.Name())
	}

	var cleanup func()
	var onPacket, onError types.EventListener
	var upgradeTimeoutTimer, checkIntervalTimer atomic.Pointer[utils.Timer]
	var completed atomic.Bool
	var stopSocketClose atomic.Pointer[types.Callable]

	onPacket = func(datas ...any) {
		data := slices.TryGetAny[*packet.Packet](datas, 0)
		if data == nil || completed.Load() {
			return
		}
		if isProbePingPacket(data) {
			socketLog.Debug("got probe ping packet, sending pong")
			// Force a polling cycle through the same owner as application sends.
			timer := utils.SetInterval(func() { s.flush(true) }, DefaultUpgradeCheckInterval)
			utils.ClearInterval(checkIntervalTimer.Swap(timer))
			if completed.Load() {
				utils.ClearInterval(timer)
				return
			}
			transport.Send([]*packet.Packet{{Type: packet.PONG, Data: strings.NewReader("probe")}})
			s.Emit("upgrading", transport)
			return
		}
		if data.Type != packet.UPGRADE || s.ReadyState() == "closed" {
			onError("unexpected packet")
			return
		}
		if !completed.CompareAndSwap(false, true) {
			return
		}
		socketLog.Debug("got upgrade packet - upgrading")
		s.upgradeState.Store(upgradeComplete)
		cleanup()
		s.Transport().Discard()

		s.clearTransport()
		if !s.setTransport(transport) {
			return
		}
		s.Emit("upgrade", transport)
		s.flush(false)
		if s.ReadyState() == "closing" {
			s.closeTransport()
		}
	}

	cleanup = func() {
		utils.ClearInterval(checkIntervalTimer.Load())
		utils.ClearTimeout(upgradeTimeoutTimer.Load())

		transport.RemoveListener("packet", onPacket)
		transport.RemoveListener("close", onError)
		transport.RemoveListener("error", onError)
		if stop := stopSocketClose.Load(); stop != nil {
			(*stop)()
		}
	}

	onError = func(errs ...any) {
		if !completed.CompareAndSwap(false, true) {
			return
		}
		reason := slices.TryGetAny[any](errs, 0)
		if reason == nil {
			reason = "transport closed"
		}
		socketLog.Debug("client did not complete upgrade - %v", reason)
		s.upgradeState.Store(upgradeIdle)
		cleanup()
		transport.Close()
	}

	// set transport upgrade timer
	upgradeTimeoutTimer.Store(utils.SetTimeout(func() {
		onError("upgrade timeout")
	}, s.server.Opts().UpgradeTimeout()))

	_ = transport.On("packet", onPacket)
	_ = transport.On("close", onError)
	_ = transport.On("error", onError)

	// Identify this attempt's registration even when its cleanup arrives late.
	stop := s.OnWithCancel("close", onError)
	stopSocketClose.Store(&stop)
	// A startup deadline may have closed the candidate before these listeners
	// were installed. Do not leave a dead candidate marked as upgrading.
	if state := transport.ReadyState(); state == "closing" || state == "closed" || s.ReadyState() == "closed" {
		onError("transport or socket closed")
	}
	// Completion may also have succeeded while an extension registered the
	// listeners. Retire every late registration, including on the open winner.
	if completed.Load() {
		cleanup()
	}
}

func isProbePingPacket(data *packet.Packet) bool {
	if data == nil || data.Type != packet.PING || data.Data == nil {
		return false
	}

	var probe [5]byte
	if _, err := io.ReadFull(data.Data, probe[:]); err != nil {
		return false
	}
	if string(probe[:]) != "probe" {
		return false
	}

	var extra [1]byte
	n, err := data.Data.Read(extra[:])
	return n == 0 && err == io.EOF
}

// Clears listeners and timers associated with current transport.
func (s *socket) clearTransport() {
	s.flushMu.Lock()
	ref := s.active.Swap(nil)
	stopControl, stopWrites := s.stopControl, s.stopWrites
	s.stopControl, s.stopWrites = nil, nil
	batches := s.sentCallbackFn
	s.sentCallbackFn = nil
	if ref != nil && stopWrites != nil && batches != nil && len(*batches) > 0 {
		if s.retiredCleanups == nil {
			s.retiredCleanups = make(map[*transports.Transport]func() types.Callable)
		}
		retainedStop := stopWrites
		s.retiredCleanups[ref] = func() types.Callable {
			clear(*batches)
			*batches = nil
			stop := retainedStop
			retainedStop = nil
			return stop
		}
		stopWrites = nil
	}
	transport := s.Transport()
	s.flushMu.Unlock()
	if stopControl != nil {
		stopControl()
	}
	if stopWrites != nil {
		stopWrites()
	}

	// ensure transport won't stay open
	transport.Close()
}

// Called upon transport considered closed.
// Possible reasons: `ping timeout`, `client error`, `parse error`,
// `transport error`, `server close`, `transport close`
func (s *socket) OnClose(reason string, description ...error) {
	s.onClose(nil, reason, description...)
}

func (s *socket) onClose(ref *transports.Transport, reason string, description ...error) bool {
	s.flushMu.Lock()
	if (ref != nil && s.active.Load() != ref) || s.readyState.Swap("closed") == "closed" {
		s.flushMu.Unlock()
		return false
	}
	s.active.Store(nil)
	s.pendingCallbacks = nil
	if s.sentCallbackFn != nil {
		clear(*s.sentCallbackFn)
		*s.sentCallbackFn = nil
		s.sentCallbackFn = nil
	}
	stops := make([]types.Callable, 0, 2+len(s.retiredCleanups))
	if s.stopControl != nil {
		stops = append(stops, s.stopControl)
		s.stopControl = nil
	}
	if s.stopWrites != nil {
		stops = append(stops, s.stopWrites)
		s.stopWrites = nil
	}
	for _, cleanup := range s.retiredCleanups {
		stops = append(stops, cleanup())
	}
	s.retiredCleanups = nil
	s.flushMu.Unlock()
	for _, stop := range stops {
		if stop != nil {
			stop()
		}
	}

	// clear timers
	utils.ClearTimeout(s.pingIntervalTimer.Load())
	utils.ClearTimeout(s.pingTimeoutTimer.Load())

	// clean writeBuffer in defer, so developers can still
	// grab the writeBuffer on 'close' event
	defer func() {
		s.flushMu.Lock()
		s.writeBuffer = nil
		s.flushMu.Unlock()
	}()

	s.Transport().Close()
	s.Emit("close", reason, slices.TryGet(description, 0))
	return true
}

// Sends a message packet.
func (s *socket) Send(
	data io.Reader,
	options *packet.Options,
	callback SendCallback,
) Socket {
	s.sendPacket(packet.MESSAGE, data, options, callback)
	return s
}

// Alias of [Send]
func (s *socket) Write(
	data io.Reader,
	options *packet.Options,
	callback SendCallback,
) Socket {
	return s.Send(data, options, callback)
}

// Sends a packet.
func (s *socket) sendPacket(
	packetType packet.Type,
	data io.Reader,
	options *packet.Options,
	callback SendCallback,
) {
	if readystate := s.ReadyState(); readystate != "closing" && readystate != "closed" {
		if log.DEBUG.Load() {
			socketLog.Debug(`sending packet "%s" (%p)`, packetType, data)
		}

		// Clone options to avoid data races when the same Options pointer
		// is shared across multiple sockets during broadcast.
		compress := true
		opts := &packet.Options{}
		if options != nil {
			opts.WsPreEncodedFrame = options.WsPreEncodedFrame
			if options.Compress != nil {
				compress = *options.Compress
			}
		}
		opts.Compress = new(compress)

		packet := &packet.Packet{
			Type:    packetType,
			Data:    data,
			Options: opts,
		}

		// exports packetCreate event
		s.Emit("packetCreate", packet)

		s.flushMu.Lock()
		if state := s.ReadyState(); state == "closing" || state == "closed" {
			s.flushMu.Unlock()
			return
		}
		s.writeBuffer = append(s.writeBuffer, packet)

		// add send callback to object, if defined
		if callback != nil {
			s.pendingCallbacks = append(s.pendingCallbacks, callback)
		}
		s.flushMu.Unlock()

		s.flush(false)
	}
}

// Attempts to flush the packets buffer.
func (s *socket) flush(forcePollingCycle bool) {
	s.flushMu.Lock()
	if s.flushing {
		s.flushMu.Unlock()
		return
	}
	s.flushing = true
	if forcePollingCycle && len(s.writeBuffer) == 0 && s.ReadyState() != "closed" {
		t := s.Transport()
		if s.active.Load() != nil && s.stopWrites != nil && t.Name() == transports.POLLING && t.Writable() {
			// Share the flush owner so a probe cannot consume a poll reserved
			// by an application batch. Its drain also owns one FIFO slot.
			*s.sentCallbackFn = append(*s.sentCallbackFn, nil)
			s.flushMu.Unlock()
			socketLog.Debug("writing a noop packet to polling for fast upgrade")
			t.Send([]*packet.Packet{{Type: packet.NOOP}})
			s.flushMu.Lock()
		}
	}
	for {
		t := s.Transport()
		if s.ReadyState() == "closed" || len(s.writeBuffer) == 0 || s.active.Load() == nil || s.stopWrites == nil || !t.Writable() {
			break
		}
		// Keep event arguments stable while later sends append to the buffer.
		packets := stdslices.Clone(s.writeBuffer)
		callbackCount := len(s.pendingCallbacks)
		s.flushMu.Unlock()

		socketLog.Debug("flushing buffer to transport")
		s.Emit("flush", packets)
		s.server.Emit("flush", s, packets)
		s.flushMu.Lock()
		// A listener can synchronously upgrade or close the socket. Commit
		// only the selected prefix after confirming the current active transport.
		t = s.Transport()
		if s.ReadyState() == "closed" || s.active.Load() == nil || s.stopWrites == nil || !t.Writable() {
			break
		}
		callbacks := append([]SendCallback(nil), s.pendingCallbacks[:callbackCount]...)
		s.pendingCallbacks = stdslices.Delete(s.pendingCallbacks, 0, callbackCount)
		s.writeBuffer = stdslices.Delete(s.writeBuffer, 0, len(packets))
		*s.sentCallbackFn = append(*s.sentCallbackFn, callbacks)
		s.flushMu.Unlock()

		t.Send(packets)
		s.Emit("drain")
		s.server.Emit("drain", s)
		s.flushMu.Lock()
	}
	s.flushing = false
	closeTransport := s.ReadyState() == "closing" && len(s.writeBuffer) == 0
	s.flushMu.Unlock()
	if closeTransport {
		s.closeTransport()
	}
}

// Get available upgrades for this socket.
func (s *socket) getAvailableUpgrades() []string {
	availableUpgrades := []string{}
	for _, upg := range s.server.Upgrades(s.Transport().Name()) {
		if s.server.Transports().Has(upg) && (s.protocol == 4 || upg != transports.WEBTRANSPORT) {
			availableUpgrades = append(availableUpgrades, upg)
		}
	}
	return availableUpgrades
}

// Closes the socket and underlying transport.
func (s *socket) Close(discard bool) {
	if discard {
		if state := s.ReadyState(); state == "open" || state == "closing" {
			// The transport may have closed before its listeners were installed.
			// Finalize the socket even when Transport.Close cannot call back.
			s.Transport().Discard()
			s.OnClose("forced close")
		}
		return
	}

	if !s.readyState.CompareAndSwap("open", "closing") {
		return
	}

	s.flushMu.Lock()
	if s.flushing || len(s.writeBuffer) > 0 {
		// The flushing owner closes after draining the final buffered batch.
		s.flushMu.Unlock()
		return
	}
	s.flushMu.Unlock()

	socketLog.Debug("the buffer is empty, closing the transport right away")
	s.closeTransport()
}

// Closes the underlying transport.
func (s *socket) closeTransport() {
	socketLog.Debug("closing the transport")
	s.Transport().Close(func() { s.OnClose("forced close") })
}
