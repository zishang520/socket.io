package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zishang520/socket.io/servers/engine/v3/config"
)

func TestInitialHeadersOnlyForHandshake(t *testing.T) {
	opts := config.DefaultServerOptions()
	opts.SetCookie(&http.Cookie{Name: "io", Value: "configured"})
	opts.SetPingInterval(time.Minute)
	s := NewServer(opts)
	defer s.Close()
	var initial, headers atomic.Int32
	connected := make(chan Socket, 1)
	_ = s.On("connection", func(args ...any) { connected <- args[0].(Socket) })
	_ = s.On("initial_headers", func(...any) { initial.Add(1) })
	_ = s.On("headers", func(...any) { headers.Add(1) })
	httpServer := httptest.NewServer(s)
	defer httpServer.Close()
	client := httpServer.Client()
	client.Timeout = 2 * time.Second
	url := httpServer.URL + "/engine.io/?EIO=4&transport=polling"

	response, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || len(body) == 0 || body[0] != '0' {
		t.Fatalf("handshake = %q, %v", body, err)
	}
	if response.Header.Get("Set-Cookie") == "" {
		t.Fatal("handshake did not include configured cookie")
	}
	var open struct{ Sid string }
	if err = json.Unmarshal(body[1:], &open); err != nil {
		t.Fatal(err)
	}
	var socket Socket
	select {
	case socket = <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not publish the connection")
	}
	socket.Send(strings.NewReader("next"), nil, nil)
	response, err = client.Get(url + "&sid=" + open.Sid)
	if err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != "4next" {
		t.Fatalf("next poll = %q, %v", body, err)
	}
	if initial.Load() != 1 || headers.Load() != 2 {
		t.Errorf("header events: initial = %d, all = %d; want 1, 2", initial.Load(), headers.Load())
	}
	if cookie := response.Header.Get("Set-Cookie"); cookie != "" {
		t.Errorf("subsequent poll repeated handshake cookie: %q", cookie)
	}
}
