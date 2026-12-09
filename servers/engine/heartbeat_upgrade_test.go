package engine

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
)

func TestEIO3HeartbeatSurvivesEstablishedUpgrade(t *testing.T) {
	opts := config.DefaultServerOptions()
	opts.SetAllowEIO3(true)
	opts.SetIdleTimeout(0)
	opts.SetPingInterval(100 * time.Millisecond)
	opts.SetPingTimeout(50 * time.Millisecond)
	server := NewServer(opts)
	network := httptest.NewServer(server)
	defer func() { server.Close(); network.Close() }()
	upgraded := make(chan struct{})
	closed := make(chan string, 1)
	_ = server.Once("connection", func(args ...any) {
		socket := args[0].(Socket)
		_ = socket.Once("upgrade", func(...any) { close(upgraded) })
		_ = socket.Once("close", func(args ...any) { closed <- args[0].(string) })
	})
	response, err := network.Client().Get(network.URL + "/engine.io/?EIO=3&transport=polling&b64=1")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	start := strings.IndexByte(string(body), '{')
	if start < 0 {
		t.Fatalf("polling OPEN=%q", body)
	}
	var opened struct{ Sid string }
	if err = json.Unmarshal(body[start:], &opened); err != nil || opened.Sid == "" {
		t.Fatalf("OPEN=%q error=%v", body, err)
	}
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(network.URL, "http")+"/engine.io/?EIO=3&transport=websocket&sid="+opened.Sid, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if err = peer.WriteMessage(websocket.TextMessage, []byte("2probe")); err != nil {
		t.Fatal(err)
	}
	if _, frame, readErr := peer.ReadMessage(); readErr != nil || string(frame) != "3probe" {
		t.Fatalf("probe=%q error=%v", frame, readErr)
	}
	if err = peer.WriteMessage(websocket.TextMessage, []byte("5")); err != nil {
		t.Fatal(err)
	}
	readinessWait(t, upgraded, "established EIO3 upgrade")
	if err = peer.WriteMessage(websocket.TextMessage, []byte("2")); err != nil {
		t.Fatal(err)
	}
	if _, frame, readErr := peer.ReadMessage(); readErr != nil || string(frame) != "3" {
		t.Fatalf("PONG=%q error=%v", frame, readErr)
	}
	select {
	case reason := <-closed:
		if reason != "ping timeout" {
			t.Fatalf("close reason=%q", reason)
		}
	case <-time.After(350 * time.Millisecond):
		t.Fatal("silent upgraded socket did not enforce its 150ms heartbeat timeout")
	}
}
