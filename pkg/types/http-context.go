package types

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// Exported sentinel errors returned by HttpContext.
var (
	ErrResponseAlreadyWritten = errors.New("response has already been written")
	ErrInvalidStatusCode      = errors.New("invalid status code")
	ErrNilRequest             = errors.New("http.Request must not be nil")
	ErrNilResponseWriter      = errors.New("http.ResponseWriter must not be nil")
)

// HTTP status code boundaries as per RFC 9110.
const (
	minStatusCode = 100
	maxStatusCode = 599
)

const (
	httpResponseFinalizing uint32 = iota + 1
	httpResponseCommitted
)

// HttpContext wraps an http.Request / http.ResponseWriter pair with request
// metadata, one-shot writing, and response completion notifications.
//
// Instances must be created with NewHttpContext. A single HttpContext is not
// meant to be written to more than once; subsequent writes return
// ErrResponseAlreadyWritten.
// Callers must synchronize direct mutations through Request() or Response().
// Register close listeners before completing the response; completion is not replayed.
type HttpContext struct {
	noCopy noCopy

	*eventEmitter

	// Publish once during setup, before constructing the transport. HTTP close
	// listeners may observe these fields concurrently with their publication.
	// IdleTimeout stores nanoseconds; convert its loaded value to time.Duration.
	IdleTimeout  atomic.Int64
	Websocket    atomic.Pointer[WebSocketConn]
	WebTransport atomic.Pointer[WebTransportConn]

	request         *http.Request
	response        http.ResponseWriter
	responseHeaders http.Header
	// Keep the construction-time cancellation scope even if Request is modified.
	ctx context.Context

	// Guard cached request bags and the response lifecycle.
	// Never hold across I/O or callbacks.
	mu sync.Mutex
	// Zero leaves the response available; nonzero states prevent new operations.
	state atomic.Uint32
	// Transport initialization is independent of HTTP response completion.
	transportClosed atomic.Bool
	responseUsers   int
	closeErr        error
	done            chan struct{}
	stopContext     func() bool

	// Request bags retain their identity and are initialized on first use.
	headers, query *ParameterBag
}

// NewHttpContext creates a fully-initialized HttpContext. It panics if either
// w or r is nil since that indicates a programming error at the caller site.
//
// Write, Flush, or request cancellation releases the cancellation registration.
func NewHttpContext(w http.ResponseWriter, r *http.Request) *HttpContext {
	if r == nil {
		panic(ErrNilRequest)
	}
	if w == nil {
		panic(ErrNilResponseWriter)
	}

	c := &HttpContext{
		eventEmitter:    &eventEmitter{},
		request:         r,
		response:        w,
		responseHeaders: w.Header(),
		ctx:             r.Context(),
		done:            make(chan struct{}),
	}

	if c.ctx.Done() != nil {
		// Cancellation may run before stopContext is assigned, so it bypasses Flush.
		c.stopContext = context.AfterFunc(c.ctx, func() {
			c.requestClose(c.ctx.Err())
		})
	}

	return c
}

func (c *HttpContext) Request() *http.Request { return c.request }

func (c *HttpContext) Context() context.Context { return c.ctx }

func (c *HttpContext) Headers() *ParameterBag {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headers == nil {
		c.headers = NewParameterBag(c.request.Header)
	}
	return c.headers
}

func (c *HttpContext) Query() *ParameterBag {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.query == nil {
		c.query = NewParameterBag(c.request.URL.Query())
	}
	return c.query
}

func (c *HttpContext) Method() string {
	return strings.ToUpper(c.request.Method)
}

func (c *HttpContext) UserAgent() string {
	value, _ := c.Headers().GetFirst("User-Agent")
	return value
}

func (c *HttpContext) Secure() bool { return c.request.TLS != nil }

func (c *HttpContext) Response() http.ResponseWriter { return c.response }

// ResponseHeaders returns the header map captured during construction so reads
// do not call ResponseWriter.Header concurrently. Modify headers before committing
// the response and serialize access whenever a goroutine modifies the map.
func (c *HttpContext) ResponseHeaders() http.Header { return c.responseHeaders }

// IsDone reports whether Write has claimed the response or finalization was requested.
func (c *HttpContext) IsDone() bool {
	return c.state.Load() != 0
}

// Done closes after finalization is requested and all response operations finish,
// before close listeners run. Use Context().Done() for cancellation
// while preparing or writing a response.
func (c *HttpContext) Done() <-chan struct{} {
	return c.done
}

// ResponseCommitted reports whether Write claimed the response or Flush
// finalized it normally. It does not imply that the body write has finished
// or succeeded. Cancellation before either operation leaves it false.
func (c *HttpContext) ResponseCommitted() bool {
	return c.state.Load() == httpResponseCommitted
}

// BeginResponse keeps ResponseWriter valid while preparing an asynchronous
// response, without marking it committed. It returns false if the response was
// already committed or finalized. Each successful call needs one EndResponse.
func (c *HttpContext) BeginResponse() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.IsDone() {
		return false
	}
	c.responseUsers++
	return true
}

// EndResponse releases a successful BeginResponse. Call it after the last access
// to ResponseWriter, including any asynchronous response preparation or writing.
func (c *HttpContext) EndResponse() {
	c.mu.Lock()
	c.responseUsers--
	c.completeResponseLocked()
	c.mu.Unlock()
}

// Write implements io.Writer by committing a response with status 200.
func (c *HttpContext) Write(data []byte) (int, error) {
	return c.WriteResponse(http.StatusOK, data)
}

// WriteResponse commits the status code and response body together. It may be
// called at most once; subsequent calls return ErrResponseAlreadyWritten.
// Invalid status codes outside [100, 599] leave the response available.
func (c *HttpContext) WriteResponse(status int, data []byte) (int, error) {
	if status < minStatusCode || status > maxStatusCode {
		return 0, ErrInvalidStatusCode
	}
	c.mu.Lock()
	if c.IsDone() {
		c.mu.Unlock()
		return 0, ErrResponseAlreadyWritten
	}
	c.state.Store(httpResponseCommitted)
	c.responseUsers++
	c.mu.Unlock()
	defer c.EndResponse()
	if c.stopContext != nil {
		c.stopContext()
	}
	c.response.WriteHeader(status)
	return c.response.Write(data)
}

// Flush requests finalization without writing a response body. An active Write
// or BeginResponse scope delays Done; Flush does not wait for those operations.
// Repeated calls do not wait for close listeners.
func (c *HttpContext) Flush() {
	if c.stopContext != nil {
		c.stopContext()
	}
	c.requestClose(nil)
}

// requestClose records the first finalization request. A response already
// committed by Write keeps ownership when its request context is canceled.
func (c *HttpContext) requestClose(err error) {
	c.mu.Lock()
	if c.IsDone() {
		c.mu.Unlock()
		return
	}
	c.closeErr = err
	c.state.Store(httpResponseFinalizing)
	c.completeResponseLocked()
	c.mu.Unlock()
}

// completeResponseLocked publishes completion after the last response operation.
// Call only while holding mu, after requesting finalization or releasing an operation.
func (c *HttpContext) completeResponseLocked() {
	if c.responseUsers != 0 || !c.IsDone() {
		return
	}
	if c.closeErr == nil {
		c.state.Store(httpResponseCommitted)
	}
	close(c.done)
	if c.ListenerCount("close") == 0 {
		c.Clear()
		return
	}
	// Completion is published before listeners run. Never wait for this
	// goroutine while holding mu; close listeners may reenter the context.
	go func() {
		c.Emit("close", c.closeErr)
		c.Clear()
	}()
}

// ClaimTransportClose assigns the upgraded connection's final close to one caller.
// A raw close listener may also claim it when the connection closes externally.
// It is independent of HTTP response completion and holds no lock during cleanup.
func (c *HttpContext) ClaimTransportClose() bool {
	return c.transportClosed.CompareAndSwap(false, true)
}
