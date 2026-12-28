// Package engine provides the Engine.IO server implementation, including HTTP/WebSocket/WebTransport handling and protocol management.
package engine

import (
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/webtransport-go"
	"github.com/zishang520/socket.io/parsers/engine/v3/packet"
	"github.com/zishang520/socket.io/parsers/engine/v3/parser"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/errors"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/log"
	"github.com/zishang520/socket.io/v3/pkg/types"
	"github.com/zishang520/socket.io/v3/pkg/utils"
	webtrans "github.com/zishang520/socket.io/v3/pkg/webtransport"
)

const (
	// DefaultWSReadBufferSize is the default read buffer size for WebSocket connections.
	DefaultWSReadBufferSize = 1024

	// DefaultWSWriteBufferSize is the default write buffer size for WebSocket connections.
	DefaultWSWriteBufferSize = 1024
)

type server struct {
	BaseServer

	httpServer *types.HttpServer
}

// new server.
func MakeServer() Server {
	s := &server{BaseServer: MakeBaseServer()}

	s.Prototype(s)

	return s
}

// create server.
func NewServer(opt any) Server {
	s := MakeServer()

	s.Construct(opt)

	return s
}

func (s *server) SetHttpServer(httpServer *types.HttpServer) {
	s.httpServer = httpServer
}

func (s *server) HttpServer() *types.HttpServer {
	return s.httpServer
}

func (s *server) CreateTransport(transportName string, ctx *types.HttpContext) (transports.Transport, error) {
	if transport, ok := s.TransportsByName()[transportName]; ok {
		return transport.New(ctx), nil
	}
	return nil, errors.ErrUnsupportedTransport
}

// Handles an Engine.IO HTTP request.
func (s *server) HandleRequest(ctx *types.HttpContext) {
	if log.DEBUG.Load() {
		serverLog.Debug(`handling "%s" http request "%s"`, ctx.Method(), ctx.Request().RequestURI)
	}

	var continuation struct {
		claimed   atomic.Bool
		completed sync.WaitGroup
	}
	continuation.completed.Add(1)
	s.Proto().ApplyMiddlewares(ctx, func(err error) {
		if !continuation.claimed.CompareAndSwap(false, true) {
			return
		}
		defer continuation.completed.Done()
		// Middleware may resume after the response ended or the request was canceled.
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}
		if err != nil {
			s.emitAbortRequest(ctx, BAD_REQUEST, map[string]any{"name": "MIDDLEWARE_FAILURE"})
			return
		}
		codeMessage, errorContext := s.Proto().Verify(ctx, false)
		// Verification may itself finish the response or cancel the request.
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}
		if codeMessage != nil {
			s.emitAbortRequest(ctx, codeMessage, errorContext)
			return
		}

		query := ctx.Query()
		sid := query.Peek("sid")
		if sid == "" {
			if codeMessage, t := s.Proto().Handshake(query.Peek("transport"), ctx); t == nil {
				abortRequest(ctx, codeMessage, nil)
			}
			return
		}
		client, ok := s.Clients().Load(sid)
		if !ok {
			abortRequest(ctx, UNKNOWN_SID, map[string]any{"sid": sid})
			return
		}
		// An upgrade can replace or discard the transport after Verify.
		transport := client.Transport()
		if transport.Discarded() || transport.Name() != query.Peek("transport") {
			abortRequest(ctx, BAD_REQUEST, map[string]any{"name": "TRANSPORT_MISMATCH"})
			return
		}
		transport.OnRequest(ctx)
	})

	// Wait for data to be written to the client.
	<-ctx.Done()
	// Cancellation retires a pending continuation, but an active Verify or
	// transport dispatch must finish before its ResponseWriter is returned.
	if continuation.claimed.CompareAndSwap(false, true) {
		continuation.completed.Done()
	}
	continuation.completed.Wait()
}

// Handles an Engine.IO HTTP Upgrade.
func (s *server) HandleUpgrade(ctx *types.HttpContext) {
	var claimed atomic.Bool
	completed := make(chan struct{})
	s.Proto().ApplyMiddlewares(ctx, func(err error) {
		if !claimed.CompareAndSwap(false, true) {
			return
		}
		defer close(completed)
		// Middleware may resume after the response ended or the request was canceled.
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}
		if err != nil {
			s.emitAbortUpgrade(ctx, BAD_REQUEST, map[string]any{"name": "MIDDLEWARE_FAILURE"})
			return
		}
		codeMessage, errorContext := s.Proto().Verify(ctx, true)
		// Verification may itself finish the response or cancel the request.
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}
		if codeMessage != nil {
			s.emitAbortUpgrade(ctx, codeMessage, errorContext)
			return
		}

		ws := &websocket.Upgrader{
			ReadBufferSize:    DefaultWSReadBufferSize,
			WriteBufferSize:   DefaultWSWriteBufferSize,
			EnableCompression: s.Opts().PerMessageDeflate() != nil,
			// Keep errors on the single emitAbortRequest response path below.
			Error: func(http.ResponseWriter, *http.Request, int, error) {},
		}

		if cors := s.Opts().Cors(); cors != nil {
			ws.CheckOrigin = func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				if origin == "" || cors.Origin == nil {
					return true
				}
				return cors.IsOriginAllowed(origin, cors.Origin)
			}
		}

		// The HTTP response headers must be finalized before the 101 response.
		headers := types.NewParameterBag(ctx.ResponseHeaders())
		if ctx.Query().Peek("sid") == "" {
			s.Emit("initial_headers", headers, ctx)
		}
		s.Emit("headers", headers, ctx)
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}

		conn, err := ws.Upgrade(ctx.Response(), ctx.Request(), headers.All())
		if err != nil {
			s.emitAbortRequest(ctx, BAD_REQUEST, map[string]any{"name": "UPGRADE_FAILURE"})
			serverLog.Debug("websocket error before upgrade: %s", err.Error())
			return
		}
		conn.SetReadLimit(s.Opts().MaxHttpBufferSize())
		s.onWebSocket(ctx, &types.WebSocketConn{EventEmitter: types.NewEventEmitter(), Conn: conn})
	})
	waitForUpgrade(ctx, &claimed, completed)
}

// Cancellation can retire a pending upgrade, but an active callback must
// finish using the ResponseWriter before the HTTP handler returns.
func waitForUpgrade(ctx *types.HttpContext, claimed *atomic.Bool, completed <-chan struct{}) {
	select {
	case <-completed:
	case <-ctx.Done():
		if !claimed.CompareAndSwap(false, true) {
			<-completed
		}
	}
}

// Called after the WebSocket handshake.
func (s *server) onWebSocket(ctx *types.HttpContext, wsc *types.WebSocketConn) {
	query := ctx.Query()
	transportName := query.Peek("transport")
	if transport, ok := s.TransportsByName()[transportName]; ok && !transport.HandlesUpgrades() {
		serverLog.Debug("transport doesnt handle upgraded requests")
		_ = wsc.Close()
		return
	}

	// get client id
	id := query.Peek("sid")

	// keep a reference to the ws.Socket
	ctx.Websocket.Store(wsc)

	if id == "" {
		if codeMessage, t := s.Proto().Handshake(transportName, ctx); t == nil {
			abortUpgrade(ctx, codeMessage, nil)
		}
		return
	}

	client, _ := s.Clients().Load(id)
	s.prepareUpgrade(transportName, ctx, client)
}

func (s *server) prepareUpgrade(transportName string, ctx *types.HttpContext, client Socket) {
	ctx.IdleTimeout.Store(int64(s.Opts().IdleTimeout()))
	var transport transports.Transport
	if !withTransportInitialization(ctx, s.Opts().UpgradeTimeout(), func(aborted func() bool) bool {
		switch {
		case client == nil:
			serverLog.Debug("upgrade attempt for closed client")
			return false
		case transportName == transports.WEBTRANSPORT && client.Protocol() != 4:
			serverLog.Debug("WebTransport requires protocol version 4")
			return false
		case client.Upgrading():
			serverLog.Debug("transport has already been trying to upgrade")
			return false
		case client.Upgraded():
			serverLog.Debug("transport had already been upgraded")
			return false
		}
		serverLog.Debug("upgrading existing transport")

		var err error
		transport, err = s.Proto().CreateTransport(transportName, ctx)
		if err != nil {
			serverLog.Debug("upgrading not existing transport")
			return false
		}
		if state := transport.ReadyState(); aborted() || state == "closing" || state == "closed" {
			return false
		}
		if transport.Protocol() != client.Protocol() {
			return false
		}
		if transportName == transports.WEBSOCKET {
			transport.SetPerMessageDeflate(s.Opts().PerMessageDeflate())
		}
		client.MaybeUpgrade(transport)
		return true
	}) {
		if transport != nil {
			transport.Close()
		}
		return
	}
	transport.Init()
}

// OnWebTransportSession runs the registered middleware and AllowRequest before
// accepting a WebTransport session. Origin checks apply both Engine.IO CORS
// and the supplied WT server's policy.
func (s *server) OnWebTransportSession(ctx *types.HttpContext, wt *webtransport.Server) {
	var claimed atomic.Bool
	completed := make(chan struct{})
	s.Proto().ApplyMiddlewares(ctx, func(err error) {
		if !claimed.CompareAndSwap(false, true) {
			return
		}
		defer close(completed)
		// Middleware may resume after the response ended or the request was canceled.
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}
		if err != nil {
			s.emitAbortRequest(ctx, BAD_REQUEST, map[string]any{"name": "MIDDLEWARE_FAILURE"})
			return
		}
		s.onWebTransportSession(ctx, wt)
	})
	waitForUpgrade(ctx, &claimed, completed)
}

func (s *server) onWebTransportSession(ctx *types.HttpContext, wt *webtransport.Server) {
	if allowRequest := s.Opts().AllowRequest(); allowRequest != nil {
		err := allowRequest(ctx)
		if ctx.IsDone() || ctx.Context().Err() != nil {
			return
		}
		if err != nil {
			s.emitAbortRequest(ctx, FORBIDDEN, map[string]any{"message": err.Error()})
			return
		}
	}

	// Validate Engine CORS per request without changing the shared WT server's
	// origin policy, which belongs to its caller and is configured before serving.
	if cors := s.Opts().Cors(); cors != nil && cors.Origin != nil {
		origin := ctx.Request().Header.Get("Origin")
		if origin != "" && !cors.IsOriginAllowed(origin, cors.Origin) {
			s.emitAbortRequest(ctx, FORBIDDEN, map[string]any{"message": "origin not allowed"})
			return
		}
	}

	if ctx.IsDone() || ctx.Context().Err() != nil {
		return
	}
	session, err := wt.Upgrade(ctx.Response(), ctx.Request())
	if err != nil {
		serverLog.Debug("upgrading failed: %s", err.Error())
		s.emitAbortRequest(ctx, BAD_REQUEST, map[string]any{"name": "UPGRADE_FAILURE"})
		return
	}

	timeout := utils.SetTimeout(func() {
		serverLog.Debug("the client failed to establish a bidirectional stream in the given period")
		_ = session.CloseWithError(0, "")
	}, s.Opts().UpgradeTimeout())
	defer utils.ClearTimeout(timeout)

	stream, err := session.AcceptStream(ctx.Context())
	if err != nil {
		serverLog.Debug("accepting WebTransport stream failed: %s", err.Error())
		_ = session.CloseWithError(http.StatusBadRequest, BAD_REQUEST.Message)
		return
	}

	wtc := webtrans.NewConn(session, stream, true, 0, 0, nil, nil, nil)
	wtc.SetReadLimit(s.Opts().MaxHttpBufferSize())

	ctx.WebTransport.Store(&types.WebTransportConn{EventEmitter: types.NewEventEmitter(), Conn: wtc})

	if idleTimeout := s.Opts().IdleTimeout(); idleTimeout > 0 {
		_ = wtc.SetReadDeadline(time.Now().Add(idleTimeout))
	}

	mt, message, err := wtc.NextReader()
	if err != nil {
		serverLog.Debug("stream is closed: %s", err.Error())
		abortUpgrade(ctx, BAD_REQUEST, nil)
		return
	}

	if mt != webtrans.TextMessage {
		serverLog.Debug("invalid WebTransport handshake")
		abortUpgrade(ctx, BAD_REQUEST, nil)
		return
	}
	payload := types.NewStringBuffer(nil)
	if _, err := payload.ReadFrom(message); err != nil {
		serverLog.Debug("WebTransport handshake data read failed: %s", err.Error())
		abortUpgrade(ctx, BAD_REQUEST, nil)
		return
	}

	utils.ClearTimeout(timeout)

	value, _ := parser.Parserv4().DecodePacket(payload)
	if value.Type != packet.OPEN {
		serverLog.Debug("invalid WebTransport handshake")
		abortUpgrade(ctx, BAD_REQUEST, nil)
		return
	}

	// WebTransport uses protocol v4 for both new sessions and upgrades.
	ctx.Query().Set("EIO", "4")
	// DecodePacket consumed the OPEN type byte from payload.
	if payload.Len() == 0 {
		if codeMessage, t := s.Proto().Handshake(transports.WEBTRANSPORT, ctx); t == nil {
			abortUpgrade(ctx, codeMessage, nil)
		}
		return
	}

	var wth struct {
		Sid string `json:"sid"`
	}

	if json.Unmarshal(payload.Bytes(), &wth) != nil || wth.Sid == "" {
		serverLog.Debug("invalid WebTransport handshake")
		abortUpgrade(ctx, BAD_REQUEST, nil)
		return
	}

	client, _ := s.Clients().Load(wth.Sid)
	s.prepareUpgrade(transports.WEBTRANSPORT, ctx, client)
}

// Captures upgrade requests for a types.HttpServer.
func (s *server) Attach(server *types.HttpServer, opts any) {
	options, _ := opts.(config.AttachOptionsInterface)
	path := s.Proto().ComputePath(options)

	_ = server.Once("close", func(...any) {
		s.Proto().Close()
	})

	_ = server.Once("listening", func(...any) {
		s.Proto().Init()
	})

	server.HandleFunc(path, s.ServeHTTP)
}

// Captures upgrade requests for a http.Handler, Need to handle server shutdown disconnecting client connections.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		serverLog.Debug(`intercepting request for path "%s"`, utils.CleanPath(r.URL.Path))
		s.HandleRequest(types.NewHttpContext(w, r))
	} else if s.Transports().Has(transports.WEBSOCKET) {
		s.HandleUpgrade(types.NewHttpContext(w, r))
	} else {
		http.Error(w, "Not Implemented", http.StatusNotImplemented)
	}
}

// Close the HTTP long-polling request
func abortRequest(ctx *types.HttpContext, codeMessage *types.CodeMessage, errorContext map[string]any) {
	serverLog.Debug("abortRequest %d, %+v", codeMessage.Code, errorContext)
	statusCode := http.StatusBadRequest
	if codeMessage.Code == FORBIDDEN.Code {
		statusCode = http.StatusForbidden
	}
	message := codeMessage.Message
	if m, ok := errorContext["message"]; ok {
		message = utils.TryCast[string](m)
	}
	ctx.ResponseHeaders().Set("Content-Type", "application/json")
	// CodeMessage contains only an int and a string, which always marshal.
	body, _ := json.Marshal(types.CodeMessage{Code: codeMessage.Code, Message: message})
	_, _ = ctx.WriteResponse(statusCode, body)
}

func (s *server) emitAbortRequest(ctx *types.HttpContext, codeMessage *types.CodeMessage, errorContext map[string]any) {
	s.Emit("connection_error", &types.ErrorMessage{
		CodeMessage: codeMessage,
		Req:         ctx,
		Context:     errorContext,
	})
	abortRequest(ctx, codeMessage, errorContext)
}

// Close the WebSocket connection
func abortUpgrade(ctx *types.HttpContext, codeMessage *types.CodeMessage, errorContext map[string]any) {
	wsConn, wtConn := ctx.Websocket.Load(), ctx.WebTransport.Load()
	if (wsConn != nil || wtConn != nil) && !ctx.ClaimTransportClose() {
		return
	}
	message := codeMessage.Message
	if m, ok := errorContext["message"]; ok {
		message = utils.TryCast[string](m)
	}

	if wsConn != nil {
		defer func() { _ = wsConn.Close() }()
		_ = wsConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, message))
	} else if wtConn != nil {
		_ = wtConn.CloseWithError(http.StatusBadRequest, message)
	} else {
		_, _ = ctx.WriteResponse(http.StatusBadRequest, []byte(message))
	}
}

func (s *server) emitAbortUpgrade(ctx *types.HttpContext, codeMessage *types.CodeMessage, errorContext map[string]any) {
	s.Emit("connection_error", &types.ErrorMessage{
		CodeMessage: codeMessage,
		Req:         ctx,
		Context:     errorContext,
	})
	abortUpgrade(ctx, codeMessage, errorContext)
}
