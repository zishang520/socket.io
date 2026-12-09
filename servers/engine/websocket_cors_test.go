package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestWebSocketCorsOriginDefaults(t *testing.T) {
	for _, test := range []struct {
		name    string
		cors    *types.Cors
		allowed bool
	}{
		{"unconfigured", nil, false},
		{"default", &types.Cors{}, true},
		{"wildcard", &types.Cors{Origin: "*"}, true},
		{"denied", &types.Cors{Origin: false}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := config.DefaultServerOptions()
			opts.SetCors(test.cors)
			server := NewServer(opts)
			network := httptest.NewServer(http.HandlerFunc(server.ServeHTTP))
			t.Cleanup(func() { server.Close(); network.Close() })
			conn, response, err := websocket.DefaultDialer.Dial(
				"ws"+strings.TrimPrefix(network.URL, "http")+"/?EIO=4&transport=websocket",
				http.Header{"Origin": {"https://other.example"}},
			)
			if conn != nil {
				t.Cleanup(func() { _ = conn.Close() })
			}
			if response != nil {
				_ = response.Body.Close()
			}
			if (err == nil) != test.allowed {
				t.Fatalf("cross-origin upgrade error=%v, want allowed=%t", err, test.allowed)
			}
		})
	}
}
