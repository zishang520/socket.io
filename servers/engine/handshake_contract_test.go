package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestUnsupportedProtocolErrorCode(t *testing.T) {
	server := NewServer(nil)
	defer server.Close()
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/?EIO=3&transport=polling", nil))
	var failure types.CodeMessage
	if err := json.Unmarshal(response.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusBadRequest || failure.Code != 5 || FORBIDDEN.Code != 4 {
		t.Fatalf("unsupported protocol response=(%d, %+v), forbidden=%d", response.Code, failure, FORBIDDEN.Code)
	}
}

func TestServerNormalizesCallerCookieOptions(t *testing.T) {
	cookie := &http.Cookie{Value: "template"}
	opts := config.DefaultServerOptions()
	opts.SetCookie(cookie)
	server := NewServer(opts)
	defer server.Close()
	if server.Opts().Cookie() != cookie || opts.Cookie() != cookie {
		t.Fatal("server replaced the configured cookie pointer")
	}
	if cookie.Name != "io" || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode || cookie.Value != "template" || cookie.HttpOnly {
		t.Fatalf("unexpected normalized cookie: %+v", *cookie)
	}
}

func TestServerHonorsExplicitCookieAttributes(t *testing.T) {
	cookie := &http.Cookie{Name: "session", Path: "/custom", Secure: true, SameSite: http.SameSiteDefaultMode}
	expected := *cookie
	opts := config.DefaultServerOptions()
	opts.SetCookie(cookie)
	server := NewServer(opts)
	defer server.Close()
	if got := server.Opts().Cookie(); !reflect.DeepEqual(got, &expected) {
		t.Fatalf("explicit cookie attributes changed: got %+v, want %+v", got, expected)
	}
}

func TestHandshakeCookieUsesSessionID(t *testing.T) {
	opts := config.DefaultServerOptions()
	cookie := &http.Cookie{
		Name: "session", Value: "template", Path: "/custom", HttpOnly: true,
		Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: 60, Partitioned: true,
	}
	opts.SetCookie(cookie)
	server := NewServer(opts)
	defer server.Close()
	network := httptest.NewServer(server)
	defer network.Close()
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			response, err := network.Client().Get(network.URL + "/?EIO=4&transport=polling&sid=")
			if err != nil {
				t.Error(err)
				return
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || len(body) == 0 || body[0] != '0' {
				t.Errorf("OPEN=%q error=%v", body, err)
				return
			}
			var open struct{ Sid string }
			if err = json.Unmarshal(body[1:], &open); err != nil || open.Sid == "" {
				t.Errorf("invalid OPEN %q: %v", body, err)
				return
			}
			cookies := response.Cookies()
			if len(cookies) != 1 || cookies[0].Name != cookie.Name || cookies[0].Value != open.Sid {
				t.Errorf("cookies=%v, session=%q", cookies, open.Sid)
				return
			}
			got := cookies[0]
			if got.Path != cookie.Path || got.HttpOnly != cookie.HttpOnly || got.Secure != cookie.Secure || got.SameSite != cookie.SameSite || got.MaxAge != cookie.MaxAge || got.Partitioned != cookie.Partitioned {
				t.Errorf("cookie attributes=%+v, want %+v", got, cookie)
			}
		})
	}
	workers.Wait()
	if server.Opts().Cookie().Value != "template" {
		t.Fatal("handshake changed the configured cookie value")
	}
}

func TestWebSocketHandshakeHeaders(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "direct"
		if upgrade {
			name = "upgrade"
		}
		t.Run(name, func(t *testing.T) {
			server := NewServer(nil)
			defer server.Close()
			var initial, all atomic.Int32
			_ = server.On("initial_headers", func(args ...any) {
				initial.Add(1)
				args[0].(*types.ParameterBag).Set("X-Engine-Initial", "yes")
			})
			_ = server.On("headers", func(args ...any) {
				all.Add(1)
				args[0].(*types.ParameterBag).Set("X-Engine-Headers", "yes")
			})
			network := httptest.NewServer(server)
			defer network.Close()
			query := "/?EIO=4&transport=websocket"
			if upgrade {
				response, err := network.Client().Get(network.URL + "/?EIO=4&transport=polling")
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || len(body) < 2 {
					t.Fatalf("OPEN=%q error=%v", body, err)
				}
				var open struct{ Sid string }
				if err = json.Unmarshal(body[1:], &open); err != nil {
					t.Fatal(err)
				}
				query += "&sid=" + open.Sid
				initial.Store(0)
				all.Store(0)
			}
			peer, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = peer.Close() }()
			wantInitial := int32(1)
			if upgrade {
				wantInitial = 0
			}
			if initial.Load() != wantInitial || all.Load() != 1 || response.Header.Get("X-Engine-Headers") != "yes" {
				t.Fatalf("initial=%d all=%d headers=%v", initial.Load(), all.Load(), response.Header)
			}
			if (response.Header.Get("X-Engine-Initial") == "yes") != !upgrade {
				t.Fatalf("initial response header=%q", response.Header.Get("X-Engine-Initial"))
			}
		})
	}
}

func TestWebSocketHeadersCanCompleteResponse(t *testing.T) {
	server := NewServer(nil)
	defer server.Close()
	_ = server.On("initial_headers", func(args ...any) {
		ctx := args[1].(*types.HttpContext)
		_, _ = ctx.WriteResponse(http.StatusAccepted, []byte("handled by headers"))
	})
	network := httptest.NewServer(server)
	defer network.Close()
	peer, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket", nil)
	if peer != nil {
		_ = peer.Close()
	}
	if err == nil || response == nil {
		t.Fatalf("unexpected upgrade result: response=%v error=%v", response, err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusAccepted || string(body) != "handled by headers" || server.ClientsCount() != 0 {
		t.Fatalf("completed response: status=%d body=%q error=%v clients=%d", response.StatusCode, body, readErr, server.ClientsCount())
	}
}
