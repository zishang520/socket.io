package engine_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	engine "github.com/zishang520/socket.io/servers/engine/v3"
	"github.com/zishang520/socket.io/servers/engine/v3/config"
	"github.com/zishang520/socket.io/v3/pkg/types"
)

func TestDefaultAttachPreservesStaticRoutes(t *testing.T) {
	server := types.NewWebServer(http.NotFoundHandler())
	server.Handle("/engine.io/assets/", http.NotFoundHandler())
	s := engine.Attach(server, nil)
	defer s.Close()

	for path, want := range map[string]string{
		"/engine.io":               "/engine.io",
		"/engine.io/":              "",
		"/engine.io/assets/app.js": "/engine.io/assets/",
	} {
		_, pattern := server.Handler(httptest.NewRequest(http.MethodGet, path, nil))
		if pattern != want {
			t.Errorf("%s matched %q, want %q", path, pattern, want)
		}
	}
}

type attachedPrototypeServer struct {
	engine.Server
	paths, closes int
}

func (s *attachedPrototypeServer) ComputePath(config.AttachOptionsInterface) string {
	s.paths++
	return "/custom-engine/"
}

func (s *attachedPrototypeServer) Close() engine.BaseServer {
	s.closes++
	return s.Server.Close()
}

func TestAttachUsesPrototypePathAndClose(t *testing.T) {
	server := &attachedPrototypeServer{Server: engine.MakeServer()}
	server.Prototype(server)
	server.Construct(nil)
	t.Cleanup(func() { server.Server.Close() })
	httpServer := types.NewWebServer(http.NotFoundHandler())
	server.Attach(httpServer, nil)
	response := httptest.NewRecorder()
	httpServer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/custom-engine/?EIO=4&transport=invalid", nil))
	if server.paths != 1 || response.Code != http.StatusBadRequest {
		t.Errorf("custom route: ComputePath calls=%d status=%d, want 1/400", server.paths, response.Code)
	}
	response = httptest.NewRecorder()
	httpServer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/engine.io?EIO=4&transport=invalid", nil))
	if response.Code != http.StatusNotFound {
		t.Errorf("default route remained registered: status=%d", response.Code)
	}
	httpServer.Emit("close")
	httpServer.Emit("close")
	if server.closes != 1 {
		t.Errorf("Close override calls=%d, want 1", server.closes)
	}
}

func TestAttachKeepsBuiltInPath(t *testing.T) {
	for _, test := range []struct {
		name, path string
		options    config.AttachOptionsInterface
	}{
		{"nil_options", "/engine.io", nil},
		{"empty_options", "/engine.io/", config.DefaultAttachOptions()},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := engine.NewServer(nil)
			t.Cleanup(func() { server.Close() })
			httpServer := types.NewWebServer(http.NotFoundHandler())
			server.Attach(httpServer, test.options)
			response := httptest.NewRecorder()
			httpServer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path+"?EIO=4&transport=invalid", nil))
			var rejection types.CodeMessage
			if err := json.Unmarshal(response.Body.Bytes(), &rejection); err != nil || response.Code != http.StatusBadRequest || rejection.Code != engine.UNKNOWN_TRANSPORT.Code {
				t.Fatalf("built-in route response=(%d, %s), decode=%v", response.Code, response.Body.String(), err)
			}
		})
	}
}

type valueErrorServer struct {
	engine.Server
	rejection *types.CodeMessage
}

func (s *valueErrorServer) Verify(*types.HttpContext, bool) (*types.CodeMessage, map[string]any) {
	return s.rejection, nil
}

func TestVerifyErrorUsesProtocolCodeValue(t *testing.T) {
	for _, copied := range []bool{false, true} {
		name := "predefined"
		code := engine.FORBIDDEN
		if copied {
			name = "value_copy"
			value := *code
			code = &value
		}
		t.Run(name, func(t *testing.T) {
			server := &valueErrorServer{Server: engine.MakeServer(), rejection: code}
			server.Prototype(server)
			server.Construct(nil)
			t.Cleanup(func() { server.Close() })
			response := httptest.NewRecorder()
			ctx := types.NewHttpContext(response, httptest.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil))
			server.HandleRequest(ctx)
			var rejection types.CodeMessage
			if err := json.Unmarshal(response.Body.Bytes(), &rejection); err != nil || response.Code != http.StatusForbidden || rejection.Code != 4 || rejection.Message != "Forbidden" {
				t.Fatalf("FORBIDDEN response=(%d, %s), decode=%v", response.Code, response.Body.String(), err)
			}
		})
	}
}
