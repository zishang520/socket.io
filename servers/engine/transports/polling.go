// Package transports implements the HTTP long-polling transport for Engine.IO.
package transports

import (
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/v3/pkg/log"
	"github.com/zishang520/socket.io/v3/pkg/queue"
	"github.com/zishang520/socket.io/v3/pkg/types"
	"github.com/zishang520/socket.io/v3/pkg/utils"
)

var pollingLog = log.NewLog("engine:polling")

var (
	gzipWriterPool = sync.Pool{
		New: func() any {
			return gzip.NewWriter(io.Discard)
		},
	}
	deflateWriterPool = sync.Pool{
		New: func() any {
			return zlib.NewWriter(io.Discard)
		},
	}
	brotliWriterPool = sync.Pool{
		New: func() any {
			return brotli.NewWriterLevel(io.Discard, brotli.DefaultCompression)
		},
	}
	zstdWriterPool = sync.Pool{
		New: func() any {
			w, _ := zstd.NewWriter(io.Discard, zstd.WithEncoderLevel(zstd.SpeedDefault))
			return w
		},
	}
)

type pollingCompressionWriter interface {
	io.WriteCloser
	Reset(io.Writer)
}

const (
	// DefaultPollingCloseTimeout is the default time to wait for pending writes before closing a polling transport.
	DefaultPollingCloseTimeout = 30_000 * time.Millisecond
)

type polling struct {
	Transport

	closeTimeout time.Duration

	// Keep request ownership and writable/discard transitions together. This
	// lock is never held while emitting events or writing an HTTP response.
	reqMu sync.Mutex
	req   *types.HttpContext

	// Serialize POST slot ownership and coordinate read interruption with HTTP
	// handler lifetime.
	dataMu        sync.Mutex
	dataCtx       atomic.Pointer[types.HttpContext]
	dataReading   bool
	dataClosed    bool
	dataAbortDone chan struct{}

	shouldClose atomic.Pointer[types.Callable]
	writeQueue  *queue.Queue
}

// HTTP polling New.
func MakePolling() Polling {
	p := &polling{Transport: MakeTransport()}

	p.Prototype(p)

	return p
}

func NewPolling(ctx *types.HttpContext) Polling {
	p := MakePolling()

	p.Construct(ctx)

	return p
}

func (p *polling) Construct(ctx *types.HttpContext) {
	p.Transport.Construct(ctx)

	p.closeTimeout = DefaultPollingCloseTimeout
	p.writeQueue = queue.New()
}

func (p *polling) Name() string {
	return POLLING
}

// Overrides onRequest.
func (p *polling) OnRequest(ctx *types.HttpContext) {
	if ctx.IsDone() || ctx.Context().Err() != nil {
		return
	}
	method := ctx.Method()

	switch method {
	case http.MethodGet:
		p.onPollRequest(ctx)
	case http.MethodPost:
		p.onDataRequest(ctx)
	default:
		_, _ = ctx.WriteResponse(http.StatusInternalServerError, nil)
	}
}

// The client sends a request awaiting for us to send data.
func (p *polling) onPollRequest(ctx *types.HttpContext) {
	onClose := types.EventListener(func(args ...any) {
		// The writer or a successor request retires a successful response.
		if len(args) > 0 && args[0] == nil {
			return
		}
		p.abortPollRequest(ctx)
	})

	_ = ctx.On("close", onClose)

	// Subscribe before publishing the request so cancellation cannot be missed.
	p.reqMu.Lock()
	if ctx.IsDone() || ctx.Context().Err() != nil {
		p.reqMu.Unlock()
		ctx.RemoveListener("close", onClose)
		return
	}
	if p.req != nil && p.req.ResponseCommitted() {
		// The client can receive a response before DoWrite calls back.
		// Cancellation alone does not commit a response.
		p.SetWritable(false)
		p.req = nil
	}
	unavailable := p.Discarded() || p.writeQueue.IsShuttingDown()
	if unavailable || p.req != nil {
		p.reqMu.Unlock()
		ctx.RemoveListener("close", onClose)
		if !unavailable {
			pollingLog.Debug("request overlap")
			p.OnError("overlap from client", nil)
		}
		_, _ = ctx.WriteResponse(http.StatusBadRequest, nil)
		return
	}
	p.req = ctx
	p.SetWritable(true)
	p.reqMu.Unlock()

	pollingLog.Debug("setting request")
	// Discard can race registration during an upgrade. Publish writable first
	// so a later discard also sees the pending response when closing.
	if p.Discarded() {
		p.releasePollRequest(ctx)
		ctx.RemoveListener("close", onClose)
		_, _ = ctx.WriteResponse(http.StatusBadRequest, nil)
		return
	}
	p.Emit("ready")

	// if we're still writable but had a pending close, trigger an empty send
	if p.Writable() && p.shouldClose.Load() != nil {
		pollingLog.Debug("triggering empty send to append close packet")
		p.Send([]*packet.Packet{
			{
				Type: packet.NOOP,
			},
		})
	}
}

func (p *polling) releasePollRequest(ctx *types.HttpContext) {
	p.reqMu.Lock()
	if p.req == ctx {
		p.SetWritable(false)
		p.req = nil
	}
	p.reqMu.Unlock()
}

func (p *polling) abortPollRequest(ctx *types.HttpContext) {
	p.reqMu.Lock()
	if p.req != ctx || ctx.ResponseCommitted() {
		p.reqMu.Unlock()
		return
	}
	// Reject a successor before releasing the canceled request's slot.
	p.Discard()
	p.SetWritable(false)
	p.req = nil
	p.reqMu.Unlock()
	p.OnError("poll connection closed prematurely", nil)
}

// The client sends a request with data.
func (p *polling) onDataRequest(ctx *types.HttpContext) {
	onClose := func(...any) {
		p.dataMu.Lock()
		if p.dataCtx.Load() != ctx || p.dataClosed || ctx.ResponseCommitted() {
			p.dataMu.Unlock()
			return
		}
		p.dataClosed = true
		reading := p.dataReading
		if !reading {
			p.dataCtx.CompareAndSwap(ctx, nil)
		}
		p.dataMu.Unlock()
		if reading {
			p.abortDataRead(ctx)
		}
		p.OnError("data request connection closed prematurely", nil)
	}

	_ = ctx.On("close", onClose)

	p.dataMu.Lock()
	if ctx.IsDone() || ctx.Context().Err() != nil {
		p.dataMu.Unlock()
		ctx.RemoveListener("close", onClose)
		return
	}
	if previous := p.dataCtx.Load(); previous != nil && (p.dataReading || !previous.ResponseCommitted()) {
		p.dataMu.Unlock()
		ctx.RemoveListener("close", onClose)
		p.OnError("data request overlap from client", nil)
		_, _ = ctx.WriteResponse(http.StatusBadRequest, nil)
		return
	}
	p.dataReading, p.dataClosed = true, false
	p.dataCtx.Store(ctx)
	p.dataMu.Unlock()

	var readDone, cleaned bool
	cleanup := func() bool {
		if cleaned {
			return false
		}
		cleaned = true
		ctx.RemoveListener("close", onClose)
		if !readDone {
			readDone = true
			p.finishDataRead(ctx)
		}
		return p.dataCtx.CompareAndSwap(ctx, nil)
	}
	defer cleanup()

	if p.Discarded() || p.writeQueue.IsShuttingDown() {
		// Also interrupt net/http's eventual drain of this unread body.
		p.abortDataRead(ctx)
		cleanup()
		rejectDataRequest(ctx)
		return
	}

	isBinary := ctx.Headers().Peek("Content-Type") == "application/octet-stream"
	if isBinary && p.Protocol() == 4 {
		cleanup()
		p.OnError("invalid content", nil)
		_, _ = ctx.WriteResponse(http.StatusBadRequest, nil)
		return
	}

	limit := p.MaxHttpBufferSize()
	if ctx.Request().ContentLength > limit {
		cleanup()
		_, _ = ctx.WriteResponse(http.StatusRequestEntityTooLarge, nil)
		return
	}

	var payload types.BufferInterface
	if isBinary {
		payload = types.NewBytesBuffer(nil)
	} else {
		payload = types.NewStringBuffer(nil)
	}
	var readErr error
	if body := ctx.Request().Body; body != nil {
		_, readErr = payload.ReadFrom(http.MaxBytesReader(nil, body, limit))
		_ = body.Close()
	}

	readDone = true
	if p.finishDataRead(ctx) || p.Discarded() || p.writeQueue.IsShuttingDown() {
		cleanup()
		rejectDataRequest(ctx)
		return
	}
	if readErr != nil {
		if !cleanup() {
			return
		}
		status := http.StatusBadRequest
		if _, exceeded := errors.AsType[*http.MaxBytesError](readErr); exceeded {
			status = http.StatusRequestEntityTooLarge
		} else {
			p.OnError("polling read error", readErr)
		}
		_, _ = ctx.WriteResponse(status, nil)
		return
	}
	if ctx.IsDone() || ctx.Context().Err() != nil {
		onClose()
		cleanup()
		rejectDataRequest(ctx)
		return
	}

	p.Proto().OnData(payload)
	if p.dataCtx.Load() != ctx || ctx.ResponseCommitted() {
		return
	}
	if ctx.Context().Err() != nil || !ctx.BeginResponse() {
		onClose()
		return
	}

	var writeErr error
	defer func() {
		ctx.EndResponse()
		if !ctx.ResponseCommitted() && ctx.Context().Err() != nil {
			onClose()
		} else if writeErr != nil {
			cleanup()
			p.OnError("polling write error", writeErr)
		}
	}()

	headers := types.NewParameterBag(map[string][]string{
		// text/html is required instead of text/plain to avoid an
		// unwanted download dialog on certain user-agents (GH-43)
		"Content-Type":   {"text/html"},
		"Content-Length": {"2"},
	})

	p.applyHeaders(ctx, headers)
	_, writeErr = io.WriteString(ctx, "ok")
}

// finishDataRead leaves the reading phase and waits for any active read-deadline
// operation to finish before returning the ResponseWriter to net/http.
func (p *polling) finishDataRead(ctx *types.HttpContext) bool {
	p.dataMu.Lock()
	if p.dataCtx.Load() != ctx || !p.dataReading {
		p.dataMu.Unlock()
		return false
	}
	done := p.dataAbortDone
	p.dataReading, p.dataAbortDone = false, nil
	p.dataMu.Unlock()
	if done != nil {
		<-done
	}
	return done != nil
}

func (p *polling) abortDataRead(ctx *types.HttpContext) {
	if ctx == nil {
		return
	}
	p.dataMu.Lock()
	if p.dataCtx.Load() != ctx || !p.dataReading || p.dataAbortDone != nil {
		p.dataMu.Unlock()
		return
	}
	done := make(chan struct{})
	p.dataAbortDone = done
	p.dataMu.Unlock()
	defer close(done)

	// Body.Close can wait for a blocked Read. A read deadline interrupts
	// it while leaving the POST handler in charge of writing the response.
	_ = http.NewResponseController(ctx.Response()).SetReadDeadline(time.Now())
}

func rejectDataRequest(ctx *types.HttpContext) {
	if ctx.ResponseCommitted() {
		return
	}
	if ctx.Request().ProtoMajor == 1 {
		ctx.ResponseHeaders().Set("Connection", "close")
	}
	if _, err := ctx.WriteResponse(http.StatusBadRequest, nil); err != nil && !ctx.ResponseCommitted() {
		// Cancellation can finalize the context before the active POST
		// handler writes its rejection. The handler still owns the writer.
		ctx.Response().WriteHeader(http.StatusBadRequest)
	}
}

// Processes the incoming data payload.
func (p *polling) OnData(data types.BufferInterface) {
	if log.DEBUG.Load() {
		pollingLog.Debug(`received "%s"`, data)
	}

	packets, err := p.Parser().DecodePayload(data)
	for _, packetData := range packets {
		if packet.CLOSE == packetData.Type {
			pollingLog.Debug("got xhr close packet")
			p.OnClose()
			return
		}

		p.OnPacket(packetData)
	}
	if err != nil {
		p.OnError("parser error", err)
	}
}

// Overrides onClose.
func (p *polling) OnClose() {
	// Finish an accepted poll before stopping the queue, and reject any GET
	// that registers after shutdown. Enqueue does not run callbacks inline.
	p.reqMu.Lock()
	if p.Writable() {
		// close pending poll request
		p.enqueueLocked([]*packet.Packet{
			{
				Type: packet.NOOP,
			},
		})
	}
	// Always tear down the write queue, even on ungraceful disconnects
	// where DoClose never runs. See the matching override on websocket
	// for the full rationale.
	p.writeQueue.TryClose()
	p.reqMu.Unlock()
	p.abortDataRead(p.dataCtx.Load())
	p.Transport.OnClose()
	// Complete a peer-closed transport without waiting for its grace timer.
	// Keep the marker until send takes it, so queued payloads still append CLOSE.
	if closeAction := p.shouldClose.Load(); closeAction != nil {
		(*closeAction)()
	}
}

// Writes a packet payload.
func (p *polling) Send(packets []*packet.Packet) {
	p.reqMu.Lock()
	p.enqueueLocked(packets)
	p.reqMu.Unlock()
}

// enqueueLocked claims the pending poll and submits its response before shutdown.
func (p *polling) enqueueLocked(packets []*packet.Packet) {
	p.SetWritable(false)
	p.writeQueue.Enqueue(func() { p.send(packets) })
}

// send runs exclusively on writeQueue, including encoding error handling.
func (p *polling) send(packets []*packet.Packet) {
	if shouldClose := p.shouldClose.Swap(nil); shouldClose != nil {
		pollingLog.Debug("appending close packet to payload")
		packets = append(packets, &packet.Packet{
			Type: packet.CLOSE,
		})
		(*shouldClose)()
	}

	compress := false
	for _, packetData := range packets {
		if packetData.Options != nil && packetData.Options.Compress != nil && *packetData.Options.Compress {
			compress = true
			break
		}
	}
	data, err := p.Parser().EncodePayload(packets, p.SupportsBinary())
	p.reqMu.Lock()
	ctx := p.req
	if err != nil {
		p.req = nil
		p.SetWritable(false)
		p.reqMu.Unlock()
		if ctx != nil {
			_, _ = ctx.WriteResponse(http.StatusInternalServerError, nil)
		}
		p.OnError("polling encode error", err)
		return
	}
	p.reqMu.Unlock()
	if ctx == nil {
		p.OnError("polling write error", nil)
		return
	}
	if log.DEBUG.Load() {
		pollingLog.Debug(`writing %#v`, data)
	}
	if ctx.Context().Err() != nil || !ctx.BeginResponse() {
		p.abortPollRequest(ctx)
		return
	}
	var completed atomic.Bool
	// The callback can be asynchronous. A panic before DoWrite returns must
	// still release the response, without releasing it twice after a callback.
	returned := false
	defer func() {
		if !returned && completed.CompareAndSwap(false, true) {
			ctx.EndResponse()
		}
	}()
	p.Proto().(Polling).DoWrite(ctx, data, &packet.Options{Compress: new(compress)}, func(err error) {
		if !completed.CompareAndSwap(false, true) {
			return
		}
		ctx.EndResponse()
		if !ctx.ResponseCommitted() && ctx.Context().Err() != nil {
			p.abortPollRequest(ctx)
			return
		}
		p.releasePollRequest(ctx)
		if err != nil {
			p.OnError("polling write error", err)
			return
		}
		p.Emit("drain")
	})
	returned = true
}

// Performs the write.
func (p *polling) DoWrite(ctx *types.HttpContext, data types.BufferInterface, options *packet.Options, callback func(error)) {
	contentType := "application/octet-stream"
	// explicit UTF-8 is required for pages not served under utf
	switch data.(type) {
	case *types.StringBuffer:
		contentType = "text/plain; charset=UTF-8"
	}

	headers := types.NewParameterBag(map[string][]string{
		"Content-Type": {contentType},
	})

	compression := p.HttpCompression()
	if compression != nil &&
		(options == nil || options.Compress == nil || *options.Compress) &&
		data.Len() >= compression.Threshold {
		accepted, _ := ctx.Headers().Gets("Accept-Encoding")
		encoding := selectPollingEncoding(accepted)
		if encoding != "" {
			var err error
			data, err = p.compress(data, encoding)
			if err != nil {
				defer callback(err)
				_, _ = ctx.WriteResponse(http.StatusInternalServerError, nil)
				return
			}
			headers.Set("Content-Encoding", encoding)
		}
	}

	headers.Set("Content-Length", strconv.Itoa(data.Len()))
	p.applyHeaders(ctx, headers)
	_, err := data.WriteTo(ctx)
	callback(err)
}

// Equal qualities retain the existing server preference. Explicit coding
// entries, including q=0, take precedence over the wildcard.
func selectPollingEncoding(headers []string) string {
	names := [...]string{"gzip", "deflate", "br", "zstd", "*"}
	quality := [len(names)]float64{-1, -1, -1, -1, -1}
	wildcard := len(names) - 1
	for _, header := range headers {
		for item := range strings.SplitSeq(header, ",") {
			name, params, _ := strings.Cut(item, ";")
			i := slices.Index(names[:], strings.ToLower(strings.TrimSpace(name)))
			if i < 0 {
				continue
			}
			q := 1.0
			for param := range strings.SplitSeq(params, ";") {
				key, value, _ := strings.Cut(strings.TrimSpace(param), "=")
				if !strings.EqualFold(strings.TrimSpace(key), "q") {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || !(parsed >= 0 && parsed <= 1) {
					q = 0
				} else {
					q = parsed
				}
				break
			}
			quality[i] = max(quality[i], q)
		}
	}
	selected, best := "", 0.0
	for i, name := range names[:wildcard] {
		q := quality[i]
		if q < 0 {
			q = quality[wildcard]
		}
		if q > best {
			selected, best = name, q
		}
	}
	return selected
}

// Compresses data.
func (p *polling) compress(data types.BufferInterface, encoding string) (types.BufferInterface, error) {
	pollingLog.Debug("compressing")
	buf := types.NewBytesBuffer(nil)
	var pool *sync.Pool
	switch encoding {
	case "gzip":
		pool = &gzipWriterPool
	case "deflate":
		pool = &deflateWriterPool
	case "br":
		pool = &brotliWriterPool
	case "zstd":
		pool = &zstdWriterPool
	default:
		return buf, nil
	}
	writer := pool.Get().(pollingCompressionWriter)
	writer.Reset(buf)
	_, err := data.WriteTo(writer)
	closeErr := writer.Close()
	pool.Put(writer)
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return buf, nil
}

// Closes the transport.
func (p *polling) DoClose(fn types.Callable) {
	pollingLog.Debug("closing")
	p.abortDataRead(p.dataCtx.Load())

	var closed atomic.Bool
	onClose := func() {
		if !closed.CompareAndSwap(false, true) {
			return
		}
		callback := fn
		fn = nil
		if callback != nil {
			callback()
		}
		p.OnClose()
	}

	// Choose and publish the close action together with GET registration.
	// Otherwise a newly writable GET can miss the pending close entirely.
	p.reqMu.Lock()
	if p.Writable() {
		p.enqueueLocked([]*packet.Packet{
			{
				Type: packet.CLOSE,
			},
		})
	} else if !p.Discarded() && !p.writeQueue.IsShuttingDown() {
		closeTimeoutTimer := utils.SetTimeout(onClose, p.closeTimeout)
		p.shouldClose.Store(new(func() {
			utils.ClearTimeout(closeTimeoutTimer)
			onClose()
		}))
		p.reqMu.Unlock()
		return
	}
	p.reqMu.Unlock()
	onClose()
}

// Applies response headers after the transport's header hooks have run.
func (p *polling) applyHeaders(ctx *types.HttpContext, headers *types.ParameterBag) {
	// prevent XSS warnings on IE
	// https://github.com/socketio/socket.io/pull/1333
	if ua := ctx.UserAgent(); strings.Contains(ua, ";MSIE") || strings.Contains(ua, "Trident/") {
		headers.Set("X-XSS-Protection", "0")
	}
	headers.Set("Cache-Control", "no-store")
	p.Emit("headers", headers, ctx)
	responseHeaders := ctx.ResponseHeaders()
	for key, values := range headers.All() {
		responseHeaders[http.CanonicalHeaderKey(key)] = values
	}
}
