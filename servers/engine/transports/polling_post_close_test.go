package transports_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	engine "github.com/zishang520/socket.io/servers/engine/v3"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/servers/engine/v3/transports"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

// Pause on an actual network body read, after the first partial payload arrived.
type incompletePollingBody struct {
	io.ReadCloser
	reads   int
	reading chan struct{}
}

func TestPollingClosedTransportReleasesUnreadHTTPPost(t *testing.T) {
	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := types.NewHttpContext(w, r)
		transport := transports.NewPolling(ctx)
		transport.SetMaxHttpBufferSize(1000)
		// Model a request dispatched after its server-side SID lookup and
		// concurrent transport close, before the POST body is read.
		transport.OnClose()
		transport.OnRequest(ctx)
		<-ctx.Done()
	}))
	defer network.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(network.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, err = fmt.Fprint(conn, "POST /?EIO=4 HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n4partial")
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusBadRequest {
		t.Fatalf("response status=%d err=%v", response.StatusCode, err)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("HTTP connection retained while draining the rejected POST: %v", err)
	}
}

func (b *incompletePollingBody) Read(data []byte) (int, error) {
	b.reads++
	if b.reads == 2 {
		close(b.reading)
	}
	return b.ReadCloser.Read(data)
}

func TestPollingCloseInterruptsIncompletePost(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, closeKind := range []string{"local", "peer", "request_context"} {
			t.Run("http2="+strconv.FormatBool(http2)+"/close="+closeKind, func(t *testing.T) {
				options := config.DefaultServerOptions()
				options.SetPingInterval(time.Hour)
				options.SetPingTimeout(time.Hour)
				server := engine.NewServer(options)
				connected := make(chan engine.Socket, 1)
				_ = server.Once("connection", func(args ...any) { connected <- args[0].(engine.Socket) })
				reading, returned := make(chan struct{}), make(chan struct{})
				var packets atomic.Int32
				addresses := make(chan string, 2)
				cancelRequest := make(chan context.CancelFunc, 1)
				network := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/health" {
						addresses <- r.RemoteAddr
						_, _ = io.WriteString(w, "ok")
						return
					}
					if r.Method == http.MethodPost {
						defer close(returned)
						addresses <- r.RemoteAddr
						ctx, cancel := context.WithCancel(r.Context())
						defer cancel()
						cancelRequest <- cancel
						r = r.WithContext(ctx)
						r.Body = &incompletePollingBody{ReadCloser: r.Body, reading: reading}
					}
					server.ServeHTTP(w, r)
				}))
				network.EnableHTTP2 = http2
				network.StartTLS()
				client := network.Client()
				client.Timeout = 3 * time.Second
				body, upload := io.Pipe()
				release := sync.OnceFunc(func() { _ = upload.Close(); _ = body.Close() })
				t.Cleanup(func() { release(); server.Close(); network.Close() })
				endpoint := network.URL + "/engine.io/?EIO=4&transport=polling"
				response, err := client.Get(endpoint)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				socket := <-connected
				_ = socket.On("message", func(...any) { packets.Add(1) })
				postDone := make(chan error, 1)
				go func() {
					postResponse, postErr := client.Post(endpoint+"&sid="+socket.Id(), "text/plain", body)
					if postErr == nil {
						_, postErr = io.Copy(io.Discard, postResponse.Body)
						_ = postResponse.Body.Close()
						if postResponse.StatusCode != http.StatusBadRequest {
							t.Errorf("incomplete POST status=%d, want 400", postResponse.StatusCode)
						}
					}
					postDone <- postErr
				}()
				if _, uploadErr := upload.Write([]byte("4partial")); uploadErr != nil {
					t.Fatal(uploadErr)
				}
				select {
				case <-reading:
				case <-time.After(time.Second):
					t.Fatal("POST did not wait for the remaining body")
				}
				postAddress := <-addresses
				switch closeKind {
				case "peer":
					socket.Transport().OnClose()
				case "request_context":
					(<-cancelRequest)()
				default:
					socket.Close(true)
				}
				select {
				case <-returned:
				case <-time.After(time.Second):
					t.Fatal("transport close retained the incomplete POST handler")
				}
				// The server has already released its request; also stop the test
				// client's independent upload goroutine before awaiting its result.
				_ = upload.Close()
				if postErr := <-postDone; postErr != nil {
					t.Fatal(postErr)
				}
				if packets.Load() != 0 {
					t.Fatal("incomplete POST delivered a partial packet")
				}
				response, err = client.Get(network.URL + "/health")
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || string(data) != "ok" {
					t.Fatalf("independent request=%q, %v", data, err)
				}
				if healthAddress := <-addresses; http2 && healthAddress != postAddress {
					t.Fatal("POST cancellation closed the shared HTTP/2 connection")
				}
			})
		}
	}
}
