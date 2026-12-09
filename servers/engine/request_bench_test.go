package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

// Measure the middleware, verification and rejection path without network I/O.
func BenchmarkRejectedRequest(b *testing.B) {
	for _, upgrade := range []bool{false, true} {
		name, transport := "polling", "polling"
		if upgrade {
			name, transport = "upgrade", "websocket"
		}
		b.Run(name, func(b *testing.B) {
			rejection := errors.New("request rejected")
			opts := config.DefaultServerOptions()
			opts.SetAllowRequest(func(*types.HttpContext) error { return rejection })
			server := NewServer(opts)
			b.Cleanup(func() { server.Close() })
			server.Use(func(_ *types.HttpContext, next func(error)) { next(nil) })
			request := httptest.NewRequest(http.MethodGet, "/?EIO=4&transport="+transport, nil)
			b.ReportAllocs()
			for b.Loop() {
				ctx := types.NewHttpContext(httptest.NewRecorder(), request)
				if upgrade {
					server.HandleUpgrade(ctx)
				} else {
					server.HandleRequest(ctx)
				}
			}
		})
	}
}

func BenchmarkFailedUpgrade(b *testing.B) {
	server := NewServer(nil)
	b.Cleanup(func() { server.Close() })
	// Engine verification succeeds; Gorilla rejects the missing Upgrade headers.
	request := httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=websocket", nil)
	b.ReportAllocs()
	for b.Loop() {
		ctx := types.NewHttpContext(httptest.NewRecorder(), request)
		server.HandleUpgrade(ctx)
	}
}
