package types

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestHttpContextRequestBagsCacheIndependentFirstReads(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/initial?value=initial", nil)
	ctx := NewHttpContext(httptest.NewRecorder(), req)
	t.Cleanup(ctx.Flush)

	req.URL.RawQuery = "value=next"
	query := ctx.Query()
	if got := query.Peek("value"); got != "next" {
		t.Fatalf("Query cached before its first read: %q", got)
	}
	req.URL.RawQuery = "value=later"
	req.Header = http.Header{"X-Value": {"next"}}
	headers := ctx.Headers()
	if got := headers.Peek("X-Value"); got != "next" {
		t.Fatalf("Headers cached before its first read: %q", got)
	}
	req.Header.Set("X-Value", "aliased")
	if got := headers.Peek("X-Value"); got != "aliased" {
		t.Fatalf("Headers lost its request map alias: %q", got)
	}
	headers.Set("X-Added", "from-bag")
	if got := req.Header.Get("X-Added"); got != "from-bag" {
		t.Fatalf("Headers writes lost their request map alias: %q", got)
	}
	req.Header = http.Header{"X-Value": {"replacement"}}

	if ctx.Query() != query || query.Peek("value") != "next" {
		t.Error("Query changed after its first read")
	}
	if ctx.Headers() != headers || headers.Peek("X-Value") != "aliased" {
		t.Error("Headers replaced its cached bag")
	}
}

func TestHttpContextRequestMetadataReadsCurrentRequest(t *testing.T) {
	req := httptest.NewRequest("get", "/initial/", nil)
	req.Header.Set("User-Agent", "initial-agent")
	ctx := NewHttpContext(httptest.NewRecorder(), req)
	t.Cleanup(ctx.Flush)

	if ctx.Method() != http.MethodGet || ctx.UserAgent() != "initial-agent" {
		t.Fatal("request metadata did not reflect the initial request")
	}

	req.Method = http.MethodPost
	req.Header.Set("User-Agent", "next-agent")
	if got := ctx.Method(); got != http.MethodPost {
		t.Errorf("Method = %q, want POST", got)
	}
	if got := ctx.UserAgent(); got != "next-agent" {
		t.Errorf("UserAgent = %q, want next-agent", got)
	}
}

func TestHttpContextUserAgentSharesHeaderSynchronization(t *testing.T) {
	ctx := NewHttpContext(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	t.Cleanup(ctx.Flush)
	ctx.Headers().Set("User-Agent", "initial")
	ctx.Headers().Add("User-Agent", "second")
	if got := ctx.UserAgent(); got != "initial" {
		t.Fatalf("UserAgent = %q, want first header value initial", got)
	}

	var workers sync.WaitGroup
	start := make(chan struct{})
	workers.Go(func() {
		<-start
		for range 1000 {
			ctx.Headers().Set("User-Agent", "updated")
		}
	})
	workers.Go(func() {
		<-start
		for range 1000 {
			_ = ctx.UserAgent()
		}
	})
	close(start)
	workers.Wait()
	if got := ctx.UserAgent(); got != "updated" {
		t.Fatalf("UserAgent = %q, want updated", got)
	}
}

func TestHttpContextConcurrentResponseHeaderReads(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		name := "HTTP1"
		if http2 {
			name = "HTTP2"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := NewHttpContext(w, r)
				defer ctx.Flush()
				ctx.ResponseHeaders().Set("X-Value", "initial")

				var workers sync.WaitGroup
				start := make(chan struct{})
				for range 2 {
					workers.Go(func() {
						<-start
						for range 1000 {
							if got := ctx.ResponseHeaders().Get("X-Value"); got != "initial" {
								t.Errorf("X-Value = %q, want initial", got)
							}
						}
					})
				}
				close(start)
				workers.Wait()
				if _, err := ctx.Write(nil); err != nil {
					t.Errorf("Write: %v", err)
				}
			}))
			server.EnableHTTP2 = http2
			if http2 {
				server.StartTLS()
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)
			response, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			if (response.ProtoMajor == 2) != http2 {
				t.Fatalf("unexpected protocol: %s", response.Proto)
			}
			if got := response.Header.Get("X-Value"); got != "initial" {
				t.Fatalf("response X-Value = %q, want initial", got)
			}
		})
	}
}
