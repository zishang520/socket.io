# Engine.IO: The Realtime Engine for Golang

[![Go Reference](https://pkg.go.dev/badge/github.com/zishang520/socket.io/servers/engine/v3.svg)](https://pkg.go.dev/github.com/zishang520/socket.io/servers/engine/v3)
[![Go Report Card](https://goreportcard.com/badge/github.com/zishang520/socket.io/servers/engine/v3)](https://goreportcard.com/report/github.com/zishang520/socket.io/servers/engine/v3)

## Overview

Engine.IO is a transport-based cross-browser/cross-device bi-directional communication layer implementation for [Socket.IO in Go](https://github.com/zishang520/socket.io/tree/v3/servers/socket). It abstracts away the differences between various transports (WebSocket, Polling, WebTransport) and provides a unified API.

## Features

- Multiple transport support (WebSocket, Polling, WebTransport)
- Automatic transport upgrade
- Stateful connections with heartbeat mechanism
- Binary data support
- Cross-browser compatibility
- Engine.IO protocol v3 and v4 support

## Installation

```bash
go get github.com/zishang520/socket.io/servers/engine/v3
```

## Quick Start

```go
package main

import (
    "github.com/zishang520/socket.io/servers/engine/v3"
    "github.com/zishang520/socket.io/servers/engine/v3/config"
    "github.com/zishang520/socket.io/v3/pkg/types"
)

func main() {
    // Configure server options
    serverOptions := &config.Options{}
    serverOptions.SetPath("/engine.io/")
    serverOptions.SetAllowEIO3(true)
    serverOptions.SetCors(&types.Cors{
        Origin:      "*",
        Credentials: true,
    })

    // Create the server before starting the HTTP listener
    server := engine.NewServer(serverOptions)

    // Handle connections
    server.On("connection", func(sockets ...any) {
        socket := sockets[0].(engine.Socket)
        socket.On("message", func(args ...any) {
            // Handle messages
        })
    })

    // Attach and start serving only after the listeners are registered
    httpServer := types.NewWebServer(nil)
    server.Attach(httpServer, serverOptions)
    httpServer.Listen(":4444", nil)

    // Keep the server running
    select {}
}
```

## Usage

### Server Initialization Methods

1. **Direct Listening**
2. **HTTP Server Integration**
3. **Custom Request Handling**
4. **WebSocket Integration**
5. **WebTransport Support**

## Configuration

### Server Options

```go
opts := &config.ServerOptions{}
opts.SetPingTimeout(20_000 * time.Millisecond)
opts.SetPingInterval(25_000 * time.Millisecond)
opts.SetUpgradeTimeout(10_000 * time.Millisecond)
opts.SetMaxHttpBufferSize(1e6)
// ...
```

Go also applies a separate `IdleTimeout` to WebSocket and WebTransport I/O,
defaulting to 120 seconds. When configuring longer heartbeat intervals, increase
this timeout or call `SetIdleTimeout(0)` to disable it; Node.js Engine.IO has no
corresponding option.

For attachment, `ComputePath(nil)` preserves `/engine.io`, while unset attach
options produce `/engine.io/`. An explicit empty path produces `/` with the
default trailing slash setting. Set the path and `AddTrailingSlash` explicitly
when sharing route configuration with a Node.js server.

### Handshake and middleware behavior

- Middleware registered with `Use` runs for polling, WebSocket, and WebTransport. WebTransport also applies `AllowRequest`, Engine.IO CORS, and the supplied WebTransport server's origin policy before accepting a session.
- `SetInitialPacket(reader)` stores the reader without reading or closing it. In-memory buffers and standard readers use an independent cursor when sent, preserving their remaining content across connections; keep these configured readers unchanged while serving. Other stream readers are consumed and closed by the encoder during sending; use an in-memory source for a reusable initial payload. `strings.Reader` and `types.StringBuffer` retain text framing; other readers retain binary framing.
- `SetCookie` configures the initial polling response's cookie attributes. Server construction fills defaults in the supplied cookie: empty name/path become `io` and `/`, and unspecified SameSite becomes Lax. Configure it before serving, and serialize server construction when sharing this pointer. Like Node.js Engine.IO, each response uses the connection's SID as its value; the configured `Value` is ignored and remains unchanged. Explicit attributes, including `HttpOnly` and `SameSiteDefaultMode`, are preserved. Configure custom WebSocket response cookies through `initial_headers`.
- Set `http.Cookie.HttpOnly` explicitly to `true` to match Node.js Engine.IO's cookie default; Go preserves the supplied boolean value.
- WebSocket `initial_headers` (new sessions) and `headers` events run before the HTTP 101 response, so header changes reach the client.
- Without an explicit `Cors.Origin`, WebSocket uses Gorilla's same-origin policy. Configure the allowed origin for cross-origin browser connections; the default Node.js WebSocket server accepts these requests without this check.
- An unsupported Engine.IO protocol version reports error code `5`; code `4` identifies a forbidden request.
- A custom `GenerateId` may use its own non-empty SID format. Once registered, the SID is accepted for subsequent polling requests and transport upgrades.

## Transport Implementations

- **Polling**: XHR/JSONP transport
- **WebSocket**: Standard WebSocket transport
- **WebTransport**: Experimental WebTransport support (Engine.IO v4)

Polling compression follows the client's `Accept-Encoding` preferences, including
`q=0` exclusions. HTTP `deflate` responses use the standard zlib format. The Go
HTTP client accepts both this format and raw DEFLATE responses from older Go
servers. Update older Go clients that explicitly request only `deflate` when
updating the server; gzip, Brotli, and Zstandard formats are unchanged.

WebTransport uses Engine.IO v4 for direct connections and upgrades, and is only
advertised for EIO4 sessions. An attempted WebTransport upgrade from an EIO3 session
is rejected while its polling connection remains available.

For WebTransport, the Engine.IO `Cors.Origin` rule and the supplied
`webtransport.Server.CheckOrigin` policy must both allow the request. Engine.IO
does not overwrite the shared WebTransport server's callback. Without a custom
callback, WebTransport retains its default same-origin policy, even when Engine.IO
CORS allows a cross-origin request. Configure `CheckOrigin` before starting the
WebTransport server when cross-origin access is required.

For example, create and configure the WebTransport server before opening its
listener (replace the origin and certificate paths for your application):

```go
package main

import (
    "log"
    "net/http"

    "github.com/quic-go/quic-go/http3"
    "github.com/quic-go/webtransport-go"
    "github.com/zishang520/socket.io/servers/engine/v3"
    "github.com/zishang520/socket.io/servers/engine/v3/config"
    "github.com/zishang520/socket.io/v3/pkg/types"
)

func main() {
    const origin = "https://app.example"
    opts := config.DefaultServerOptions()
    opts.SetTransports(types.NewSet(engine.WebTransport))
    opts.SetCors(&types.Cors{Origin: origin})
    eio := engine.NewServer(opts)
    defer eio.Close()
    // Register connection and message listeners before serving.

    wt := &webtransport.Server{
        H3: &http3.Server{Addr: ":4433"},
        CheckOrigin: func(r *http.Request) bool {
            return r.Header.Get("Origin") == origin
        },
    }
    defer wt.Close()
    mux := http.NewServeMux()
    mux.HandleFunc("/engine.io/", func(w http.ResponseWriter, r *http.Request) {
        eio.OnWebTransportSession(types.NewHttpContext(w, r), wt)
    })
    wt.H3.Handler = mux
    if err := wt.ListenAndServeTLS("cert.pem", "key.pem"); err != nil {
        log.Print(err)
    }
}
```

Both origin policies above are set before serving. The convenience method
`HttpServer.ListenWebTransportTLS` starts serving before it returns, so configure
an explicit `webtransport.Server` as above when a custom origin policy is needed.

### Connection initialization

For WebSocket and WebTransport sessions, the server starts reading packets after
the synchronous `connection` listeners return. Register your `data`, `message`,
`error`, and `close` listeners in that callback; do not block it waiting for an
incoming packet. During transport upgrades, reading starts after the probe
listeners have been installed.

For a new managed stream session, the server calls `Socket.Init()` after
initialization succeeds, then `Transport.Init()` to start reading. A delayed
initialization callback therefore does not consume the PONG deadline while
inbound heartbeat packets cannot yet be processed. `Socket.Init()` activates
heartbeats once; repeated calls, including after an upgrade, have no effect.
Polling retains its existing automatic heartbeat initialization during construction.
When constructing a WebSocket or WebTransport Socket directly with `NewSocket`
or `MakeSocket` followed by `Construct`, register its listeners, call
`socket.Init()`, then call `transport.Init()` to begin reading.

`UpgradeTimeout` also bounds this stream initialization phase (10 seconds by
default). If construction or a synchronous connection callback exceeds that
budget, the server closes the WebSocket connection or WebTransport session and
cancels reader startup.
A constructor returning after cancellation cannot publish a live connection or
read buffered packets. An expired upgrade candidate does not close its existing
polling session. A non-positive `UpgradeTimeout` expires immediately; it does not
disable this protection. Completion also checks the elapsed budget in case the
timer callback has not yet run.

This deadline cannot interrupt arbitrary Go application code. Custom constructors
and callbacks must apply their own cancellation or deadlines to blocking work.
It does not extend client-side connection or heartbeat deadlines; initialization
callbacks should remain short.

The server manages this ordering automatically for transports returned by its
factories. Standalone `NewWebSocket` and `NewWebTransport` callers must register
their listeners and then call `Init()`; construction alone does not start reading.

### Custom transports

Custom transport builders and `CreateTransport` overrides retain the
`Make → Prototype → Construct` pattern. `Construct` prepares the backend, writer,
and close/error handlers. Implement `Init()` to start a custom reader only after
listeners are ready; factories and constructors must not call it themselves or
emit inbound packets. The base and Polling transports have a no-op `Init()`.

```go
type customTransport struct {
    transports.Transport
    initialized atomic.Bool
}

func newCustomTransport(ctx *types.HttpContext) transports.Transport {
    t := &customTransport{Transport: transports.MakeTransport()}
    t.Prototype(t)
    t.Construct(ctx)
    return t
}

func (t *customTransport) Construct(ctx *types.HttpContext) {
    t.Transport.Construct(ctx)
    // Initialize the backend, writer, and close/error handlers here.
}

func (t *customTransport) Init() {
    if !t.initialized.CompareAndSwap(false, true) {
        return
    }
    if state := t.ReadyState(); state == "closing" || state == "closed" {
        return
    }
    go t.read()
}
```

Use `sync/atomic` for the flag. `Init()` is idempotent and must not start a new
reader after closing begins. An `opening` transport may start its reader and wait
for backend readiness; it still controls `Writable`, emits `ready`, and releases
that wait on close. An override that delegates to a built-in transport must not
start a second reader.

Engine.IO calls `Init()` after connection initialization or upgrade probe
registration succeeds. Upgrades initialize only the candidate transport;
the existing Socket heartbeat continues without being restarted.

Polling transports may fully override `DoWrite`. Prepare the response headers and
body, commit with `ctx.Write` (or `io.Copy` into `ctx`), then invoke the supplied
completion callback. The next GET can be accepted once the response is committed,
even if the writer or callback has not returned. Request ownership is managed by
the base transport.

The base transport keeps the HTTP handler alive throughout response preparation
and writing, until that completion callback is invoked. The callback must be
called exactly once and means that the override will no longer access the
response, including its headers. During an asynchronous `DoWrite`, observe
`ctx.Context().Done()` for cancellation; `ctx.Done()` waits for response work to
finish, so waiting for it before calling the completion callback would deadlock.

Other asynchronous integrations can use `ctx.BeginResponse()` before accessing
the response and pair each successful call with `ctx.EndResponse()` after its last
access. Preparing a response does not mark it committed. Cancellation or an
explicit `ctx.Flush()` requests finalization but does not release an active
response operation; the last operation to finish closes `ctx.Done()`.

Middleware that wraps `http.ResponseWriter` should expose
`Unwrap() http.ResponseWriter` for Go's `http.ResponseController`. Polling uses
request deadlines to interrupt an unfinished POST when the transport closes;
the POST handler owns response completion. Wrappers that hide the underlying
response's read-deadline support cannot provide the same cancellation behavior.

See [the API migration guide](../../docs/UPGRADE.md#httpcontext-api-migration) for
the updated response and connection attributes.

## Events

### Server Events

- `connection`: New client connection
- `connection_error`: Connection error
- `flush`: Buffer flush
- `drain`: Buffer drain

### Socket Events

- `message`: Incoming message
- `close`: Connection closed
- `error`: Error occurred
- `flush`: Write buffer flush
- `drain`: Write buffer drained
- `packet`: Raw packet received
- `packetCreate`: Before packet send
- `heartbeat`: Ping/Pong received

## Development

### Prerequisites

- Go 1.26.0+
- Make

### Testing

```bash
make test
```

### Debugging

Set the DEBUG environment variable:

```bash
DEBUG=engine*
```

## Contributing

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## License

MIT License - see [LICENSE](LICENSE) for details.

## Support

- [Documentation](https://pkg.go.dev/github.com/zishang520/socket.io/servers/engine/v3)
- [Issue Tracker](https://github.com/zishang520/socket.io/issues)
