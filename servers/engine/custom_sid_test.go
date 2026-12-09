package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

type customSIDServer struct {
	Server
	sid string
}

func (s *customSIDServer) GenerateId(*types.HttpContext) string { return s.sid }

func TestCustomGeneratedSIDRemainsUsable(t *testing.T) {
	for _, sid := range []string{strings.Repeat("a", 64), "session~custom"} {
		t.Run(sid, func(t *testing.T) {
			s := &customSIDServer{Server: MakeServer(), sid: sid}
			s.Prototype(s)
			s.Construct(nil)
			t.Cleanup(func() { s.Close() })
			connected := make(chan struct{})
			_ = s.On("connection", func(args ...any) {
				readinessEcho(t, args[0].(Socket))
				close(connected)
			})
			httpServer := httptest.NewServer(s)
			t.Cleanup(httpServer.Close)
			httpServer.Client().Timeout = 3 * time.Second
			if got := readinessPollingHandshake(t, httpServer); got != sid {
				t.Fatalf("OPEN sid=%q, want %q", got, sid)
			}
			readinessWait(t, connected, "custom SID registration")
			query := "/engine.io/?EIO=4&transport=polling&sid=" + url.QueryEscape(sid)
			response, err := httpServer.Client().Post(httpServer.URL+query, "text/plain", strings.NewReader("4custom-sid"))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK || string(body) != "ok" {
				t.Errorf("POST status=%d body=%q error=%v", response.StatusCode, body, err)
			} else {
				response, err = httpServer.Client().Get(httpServer.URL + query)
				if err != nil {
					t.Fatal(err)
				}
				body, err = io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || response.StatusCode != http.StatusOK || string(body) != "4custom-sid" {
					t.Errorf("GET status=%d body=%q error=%v", response.StatusCode, body, err)
				}
			}
			wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/engine.io/?EIO=4&transport=websocket&sid=" + url.QueryEscape(sid)
			client, response, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				if response != nil {
					_ = response.Body.Close()
				}
				t.Fatalf("custom SID websocket upgrade: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
			if err = client.WriteMessage(websocket.TextMessage, []byte("2probe")); err != nil {
				t.Fatal(err)
			}
			_, body, err = client.ReadMessage()
			if err != nil || string(body) != "3probe" {
				t.Fatalf("probe=%q error=%v", body, err)
			}
			if err = client.WriteMessage(websocket.TextMessage, []byte("5")); err != nil {
				t.Fatal(err)
			}
			if err = client.WriteMessage(websocket.TextMessage, []byte("4upgraded")); err != nil {
				t.Fatal(err)
			}
			_, body, err = client.ReadMessage()
			if err != nil || string(body) != "4upgraded" {
				t.Fatalf("upgraded message=%q error=%v", body, err)
			}
		})
	}
}

func TestUnknownSIDKeepsErrorClassification(t *testing.T) {
	server := NewServer(nil)
	t.Cleanup(func() { server.Close() })
	for _, scenario := range []struct {
		sid  string
		code *types.CodeMessage
		name string
	}{
		{"unknown-session", UNKNOWN_SID, ""},
		{strings.Repeat("a", 64), BAD_REQUEST, "INVALID_SID"},
		{"unknown~session", BAD_REQUEST, "INVALID_SID"},
	} {
		t.Run(scenario.sid, func(t *testing.T) {
			ctx := types.NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet,
				"/?EIO=4&transport=polling&sid="+url.QueryEscape(scenario.sid), nil))
			t.Cleanup(ctx.Flush)
			code, detail := server.Verify(ctx, false)
			if code != scenario.code || detail["sid"] != scenario.sid {
				t.Fatalf("code=%v context=%v", code, detail)
			}
			if scenario.name != "" && detail["name"] != scenario.name {
				t.Fatalf("error context=%v, want name=%q", detail, scenario.name)
			}
		})
	}
}
