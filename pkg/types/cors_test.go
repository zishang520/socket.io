package types

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"
)

func createTestContext(method, origin string) *HttpContext {
	req := httptest.NewRequest(method, "/", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	return NewHttpContext(w, req)
}

func TestCorsWildcardOrigin(t *testing.T) {
	ctx := createTestContext("GET", "http://example.com")

	options := &Cors{
		Origin:               "*",
		Methods:              "GET,POST",
		PreflightContinue:    false,
		OptionsSuccessStatus: 204,
	}

	called := false
	CorsMiddleware(options, ctx, func(err error) {
		called = true
	})

	if !called {
		t.Error("Expected next handler to be called")
	}
}

func TestCorsFixedOrigin(t *testing.T) {
	ctx := createTestContext("GET", "http://allowed.com")

	options := &Cors{
		Origin:            "http://allowed.com",
		Methods:           "GET",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://allowed.com" {
		t.Errorf("Expected origin 'http://allowed.com', got %q", origin)
	}
}

func TestCorsRegexOrigin(t *testing.T) {
	ctx := createTestContext("GET", "http://sub.example.com")

	options := &Cors{
		Origin:            regexp.MustCompile(`^http://.*\.example\.com$`),
		Methods:           "GET",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://sub.example.com" {
		t.Errorf("Expected allowed origin, got %q", origin)
	}
}

func TestCorsNotAllowedOrigin(t *testing.T) {
	ctx := createTestContext("GET", "http://malicious.com")

	options := &Cors{
		Origin:            "http://allowed.com",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	// When request origin doesn't match, ACAO header is omitted entirely
	// so the browser blocks the request without leaking the allowed origin.
	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "" {
		t.Errorf("Expected empty ACAO header for non-matching origin, got %q", origin)
	}
}

func TestCorsAllowedOriginSlice(t *testing.T) {
	ctx := createTestContext("GET", "http://allowed2.com")

	options := &Cors{
		Origin:            []any{"http://allowed1.com", "http://allowed2.com"},
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://allowed2.com" {
		t.Errorf("Expected origin 'http://allowed2.com', got %q", origin)
	}
}

func TestCorsBoolOrigin(t *testing.T) {
	ctx := createTestContext("GET", "http://example.com")

	options := &Cors{
		Origin:            true,
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://example.com" {
		t.Errorf("Expected origin to be reflected, got %q", origin)
	}
}

func TestCorsMethods(t *testing.T) {
	ctx := createTestContext("OPTIONS", "")

	options := &Cors{
		Origin:            "*",
		Methods:           "GET,POST,PUT,DELETE",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	methods := ctx.ResponseHeaders().Get("Access-Control-Allow-Methods")
	if methods != "GET,POST,PUT,DELETE" {
		t.Errorf("Expected methods 'GET,POST,PUT,DELETE', got %q", methods)
	}
}

func TestCorsMethodsSlice(t *testing.T) {
	ctx := createTestContext("OPTIONS", "")

	options := &Cors{
		Origin:            "*",
		Methods:           []string{"GET", "POST"},
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	methods := ctx.ResponseHeaders().Get("Access-Control-Allow-Methods")
	if methods != "GET,POST" {
		t.Errorf("Expected methods 'GET,POST', got %q", methods)
	}
}

func TestCorsCredentials(t *testing.T) {
	ctx := createTestContext("GET", "")

	options := &Cors{
		Origin:            "*",
		Credentials:       true,
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	credentials := ctx.ResponseHeaders().Get("Access-Control-Allow-Credentials")
	if credentials != "true" {
		t.Errorf("Expected credentials 'true', got %q", credentials)
	}
}

func TestCorsNoCredentials(t *testing.T) {
	ctx := createTestContext("GET", "")

	options := &Cors{
		Origin:            "*",
		Credentials:       false,
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	credentials := ctx.ResponseHeaders().Get("Access-Control-Allow-Credentials")
	if credentials != "" {
		t.Errorf("Expected no credentials header, got %q", credentials)
	}
}

func TestCorsMaxAge(t *testing.T) {
	ctx := createTestContext("OPTIONS", "")

	options := &Cors{
		Origin:            "*",
		MaxAge:            "3600",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	maxAge := ctx.ResponseHeaders().Get("Access-Control-Max-Age")
	if maxAge != "3600" {
		t.Errorf("Expected max age '3600', got %q", maxAge)
	}
}

func TestCorsExposedHeaders(t *testing.T) {
	ctx := createTestContext("GET", "")

	options := &Cors{
		Origin:            "*",
		ExposedHeaders:    "X-Custom-Header, X-Another",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	exposed := ctx.ResponseHeaders().Get("Access-Control-Expose-Headers")
	if exposed != "X-Custom-Header, X-Another" {
		t.Errorf("Expected exposed headers 'X-Custom-Header, X-Another', got %q", exposed)
	}
}

func TestCorsExposedHeadersSlice(t *testing.T) {
	ctx := createTestContext("GET", "")

	options := &Cors{
		Origin:            "*",
		ExposedHeaders:    []string{"X-One", "X-Two"},
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	exposed := ctx.ResponseHeaders().Get("Access-Control-Expose-Headers")
	if exposed != "X-One,X-Two" {
		t.Errorf("Expected exposed headers 'X-One,X-Two', got %q", exposed)
	}
}

func TestCorsAllowedHeaders(t *testing.T) {
	ctx := createTestContext("OPTIONS", "")

	options := &Cors{
		Origin:            "*",
		AllowedHeaders:    "Content-Type, Authorization",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	allowed := ctx.ResponseHeaders().Get("Access-Control-Allow-Headers")
	if allowed != "Content-Type, Authorization" {
		t.Errorf("Expected allowed headers 'Content-Type, Authorization', got %q", allowed)
	}
}

func TestCorsReflectRequestHeaders(t *testing.T) {
	req := httptest.NewRequest("OPTIONS", "/", nil)
	req.Header.Set("Access-Control-Request-Headers", "X-Custom, X-Another")
	w := httptest.NewRecorder()
	ctx := NewHttpContext(w, req)

	options := &Cors{
		Origin:            "*",
		PreflightContinue: false,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	allowed := ctx.ResponseHeaders().Get("Access-Control-Allow-Headers")
	if allowed != "X-Custom, X-Another" {
		t.Errorf("Expected to reflect request headers, got %q", allowed)
	}
}

func TestCorsPreflightContinue(t *testing.T) {
	ctx := createTestContext("OPTIONS", "http://example.com")

	called := false
	options := &Cors{
		Origin:               "*",
		PreflightContinue:    true,
		OptionsSuccessStatus: 200,
	}

	CorsMiddleware(options, ctx, func(err error) {
		called = true
	})

	if !called {
		t.Error("Expected next handler to be called with PreflightContinue=true")
	}
}

func TestCorsPreflightNoContinue(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		want   int
	}{
		{"no_content", http.StatusNoContent, http.StatusNoContent},
		{"custom", http.StatusAccepted, http.StatusAccepted},
		{"unset_direct_options", 0, http.StatusOK},
		{"invalid_direct_options", 600, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := createTestContext(http.MethodOptions, "http://example.com")
			t.Cleanup(ctx.Flush)
			options := &Cors{Origin: "*", OptionsSuccessStatus: test.status}
			CorsMiddleware(options, ctx, func(error) {
				t.Error("preflight unexpectedly continued to the next handler")
			})
			if got := ctx.Response().(*httptest.ResponseRecorder).Code; got != test.want {
				t.Errorf("preflight status = %d, want %d", got, test.want)
			}
			if contentLength := ctx.ResponseHeaders().Get("Content-Length"); contentLength != "0" {
				t.Errorf("Content-Length = %q, want 0", contentLength)
			}
			select {
			case <-ctx.Done():
			default:
				t.Error("preflight did not complete its response")
			}
		})
	}
}

func TestCorsMiddlewareWrapper(t *testing.T) {
	ctx := createTestContext("GET", "http://example.com")

	middleware := MiddlewareWrapper(&Cors{
		Origin: "http://custom.com",
	})

	called := false
	middleware(ctx, func(err error) {
		called = true
	})

	if !called {
		t.Error("Expected middleware to call next handler")
	}
}

func TestCorsMiddlewareWrapperNilOptions(t *testing.T) {
	ctx := createTestContext("GET", "http://example.com")

	middleware := MiddlewareWrapper(nil)

	called := false
	middleware(ctx, func(err error) {
		called = true
	})

	if !called {
		t.Error("Expected middleware with nil options to call next handler")
	}
}

func TestCorsMiddlewareWrapperNilOrigin(t *testing.T) {
	ctx := createTestContext("GET", "")

	middleware := MiddlewareWrapper(&Cors{
		Origin: nil,
	})

	called := false
	middleware(ctx, func(err error) {
		called = true
	})

	if !called {
		t.Error("Expected middleware with nil origin to call next handler")
	}
}

// --- New tests for enhanced IsOriginAllowed and configureOrigin ---

func TestIsOriginAllowed_StringSlice(t *testing.T) {
	c := &Cors{}
	allowed := []string{"http://a.com", "http://b.com"}
	if !c.IsOriginAllowed("http://b.com", allowed) {
		t.Error("Expected http://b.com to be allowed")
	}
	if c.IsOriginAllowed("http://c.com", allowed) {
		t.Error("Expected http://c.com to be rejected")
	}
}

func TestIsOriginAllowed_StringSliceCaseInsensitive(t *testing.T) {
	c := &Cors{}
	allowed := []string{"http://Example.COM"}
	if !c.IsOriginAllowed("http://example.com", allowed) {
		t.Error("Expected case-insensitive match to succeed")
	}
}

func TestIsOriginAllowed_FuncCallback(t *testing.T) {
	c := &Cors{}
	fn := func(origin string) bool {
		return origin == "http://dynamic.com"
	}
	if !c.IsOriginAllowed("http://dynamic.com", fn) {
		t.Error("Expected func callback to allow http://dynamic.com")
	}
	if c.IsOriginAllowed("http://other.com", fn) {
		t.Error("Expected func callback to reject http://other.com")
	}
}

func TestIsOriginAllowed_StringCaseInsensitive(t *testing.T) {
	c := &Cors{}
	if !c.IsOriginAllowed("HTTP://EXAMPLE.COM", "http://example.com") {
		t.Error("Expected case-insensitive string match")
	}
}

func TestIsOriginAllowed_UnsupportedType(t *testing.T) {
	c := &Cors{}
	if c.IsOriginAllowed("http://x.com", 42) {
		t.Error("Expected unsupported type to return false")
	}
}

func TestIsOriginAllowed_BoolFalse(t *testing.T) {
	c := &Cors{}
	if c.IsOriginAllowed("http://any.com", false) {
		t.Error("Expected bool false to reject")
	}
}

func TestIsOriginAllowed_NestedAnySlice(t *testing.T) {
	c := &Cors{}
	allowed := []any{
		"http://a.com",
		regexp.MustCompile(`^http://.*\.example\.com$`),
		func(origin string) bool { return origin == "http://dynamic.com" },
	}
	if !c.IsOriginAllowed("http://a.com", allowed) {
		t.Error("Expected string in []any to match")
	}
	if !c.IsOriginAllowed("http://sub.example.com", allowed) {
		t.Error("Expected regexp in []any to match")
	}
	if !c.IsOriginAllowed("http://dynamic.com", allowed) {
		t.Error("Expected func in []any to match")
	}
	if c.IsOriginAllowed("http://evil.com", allowed) {
		t.Error("Expected non-matching origin to be rejected")
	}
}

func TestCorsEmptyOriginHeader(t *testing.T) {
	ctx := createTestContext("GET", "")

	options := &Cors{
		Origin:  "http://allowed.com",
		Methods: "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	// No Origin header → CORS does not apply, ACAO should be absent.
	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "" {
		t.Errorf("Expected no ACAO header for empty Origin, got %q", origin)
	}
}

func TestCorsFixedOriginCaseInsensitive(t *testing.T) {
	ctx := createTestContext("GET", "HTTP://ALLOWED.COM")

	options := &Cors{
		Origin:  "http://allowed.com",
		Methods: "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://allowed.com" {
		t.Errorf("Expected case-insensitive fixed origin match, got %q", origin)
	}
}

func TestCorsFixedOriginMismatchOmitsHeader(t *testing.T) {
	ctx := createTestContext("GET", "http://evil.com")

	options := &Cors{
		Origin:  "http://allowed.com",
		Methods: "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "" {
		t.Errorf("Expected ACAO to be omitted for mismatched origin, got %q", origin)
	}
}

func TestCorsReflectOriginNotAllowedOmitsHeader(t *testing.T) {
	ctx := createTestContext("GET", "http://evil.com")

	options := &Cors{
		Origin:  regexp.MustCompile(`^http://good\.com$`),
		Methods: "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "" {
		t.Errorf("Expected ACAO to be omitted for non-allowed origin, got %q", origin)
	}
}

func TestCorsWildcardWithCredentialsReflectsOrigin(t *testing.T) {
	ctx := createTestContext("GET", "http://specific.com")

	options := &Cors{
		Origin:      "*",
		Credentials: true,
		Methods:     "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://specific.com" {
		t.Errorf("Expected reflected origin with wildcard+credentials, got %q", origin)
	}
	creds := ctx.ResponseHeaders().Get("Access-Control-Allow-Credentials")
	if creds != "true" {
		t.Errorf("Expected credentials 'true', got %q", creds)
	}
}

func TestCorsPreflightNoExposeHeaders(t *testing.T) {
	ctx := createTestContext("OPTIONS", "http://example.com")

	options := &Cors{
		Origin:               "*",
		Methods:              "GET",
		ExposedHeaders:       "X-Custom",
		PreflightContinue:    false,
		OptionsSuccessStatus: 204,
	}

	CorsMiddleware(options, ctx, func(err error) {})

	exposed := ctx.ResponseHeaders().Get("Access-Control-Expose-Headers")
	if exposed != "" {
		t.Errorf("Expected no Expose-Headers in preflight, got %q", exposed)
	}
}

func TestCorsActualResponseHasExposeHeaders(t *testing.T) {
	ctx := createTestContext("GET", "http://example.com")

	options := &Cors{
		Origin:         "*",
		Methods:        "GET",
		ExposedHeaders: "X-Custom",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	exposed := ctx.ResponseHeaders().Get("Access-Control-Expose-Headers")
	if exposed != "X-Custom" {
		t.Errorf("Expected Expose-Headers in actual response, got %q", exposed)
	}
}

func TestCorsStringSliceOriginMiddleware(t *testing.T) {
	ctx := createTestContext("GET", "http://b.com")

	options := &Cors{
		Origin:  []string{"http://a.com", "http://b.com"},
		Methods: "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://b.com" {
		t.Errorf("Expected reflected origin from []string, got %q", origin)
	}
}

func TestCorsFuncOriginMiddleware(t *testing.T) {
	ctx := createTestContext("GET", "http://dynamic.com")

	options := &Cors{
		Origin: func(origin string) bool {
			return origin == "http://dynamic.com"
		},
		Methods: "GET",
	}

	CorsMiddleware(options, ctx, func(err error) {})

	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "http://dynamic.com" {
		t.Errorf("Expected reflected origin from func, got %q", origin)
	}
}

func TestMiddlewareWrapperDefaults(t *testing.T) {
	mw := MiddlewareWrapper(&Cors{})

	ctx := createTestContext("GET", "http://example.com")
	called := false
	mw(ctx, func(err error) { called = true })

	if !called {
		t.Error("Expected next to be called")
	}
	// Origin defaults to "*"
	origin := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin")
	if origin != "*" {
		t.Errorf("Expected default wildcard origin, got %q", origin)
	}
}

func TestCorsHeaderListEmptyValues(t *testing.T) {
	for _, tt := range []struct {
		name        string
		value       any
		wantMethods bool
		wantHeaders bool
	}{
		{"nil", nil, false, false},
		{"empty string", "", true, false},
		{"nil slice", []string(nil), true, false},
		{"empty slice", []string{}, true, false},
		{"single empty string", []string{""}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options := &Cors{Origin: "*", Methods: tt.value, AllowedHeaders: tt.value, ExposedHeaders: tt.value, PreflightContinue: true}
			preflight := createTestContext(http.MethodOptions, "https://example.com")
			CorsMiddleware(options, preflight, func(error) {})
			for key, present := range map[string]bool{
				"Access-Control-Allow-Methods": tt.wantMethods,
				"Access-Control-Allow-Headers": tt.wantHeaders,
			} {
				headers := preflight.ResponseHeaders()
				value := headers.Get(key)
				_, ok := headers[http.CanonicalHeaderKey(key)]
				if ok != present || value != "" {
					t.Errorf("%s = (%q, %t), want (empty, %t)", key, value, ok, present)
				}
			}
			actual := createTestContext(http.MethodGet, "https://example.com")
			CorsMiddleware(options, actual, func(error) {})
			headers := actual.ResponseHeaders()
			value := headers.Get("Access-Control-Expose-Headers")
			_, ok := headers["Access-Control-Expose-Headers"]
			if ok != tt.wantHeaders || value != "" {
				t.Errorf("exposed headers = (%q, %t), want (empty, %t)", value, ok, tt.wantHeaders)
			}
		})
	}
}

func TestCorsHeadersAlias(t *testing.T) {
	for _, tt := range []struct {
		name    string
		allowed any
		want    string
	}{
		{"unset", nil, "X-Alias"},
		{"empty string", "", ""},
		{"nil slice", []string(nil), ""},
		{"explicit", "X-Explicit", "X-Explicit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := createTestContext(http.MethodOptions, "https://example.com")
			options := &Cors{Origin: "*", AllowedHeaders: tt.allowed, Headers: "X-Alias", PreflightContinue: true}
			CorsMiddleware(options, ctx, func(error) {})
			if got := ctx.ResponseHeaders().Get("Access-Control-Allow-Headers"); got != tt.want {
				t.Fatalf("allowed headers = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCorsOriginCallbackUpdatesOptionsAndHeaders(t *testing.T) {
	ctx := createTestContext(http.MethodOptions, "https://example.com")
	options := &Cors{Methods: "GET", PreflightContinue: true}
	calls := 0
	options.Origin = func(origin string) bool {
		calls++
		// The request method has already been captured, while options and
		// requested headers are still read after this callback.
		ctx.request.Method = http.MethodGet
		ctx.request.Header.Set("Access-Control-Request-Headers", "X-Callback")
		options.Credentials = true
		return origin == "https://example.com"
	}
	CorsMiddleware(options, ctx, func(err error) {
		if err != nil || calls != 1 {
			t.Fatalf("next called with err=%v after %d origin callbacks", err, calls)
		}
		for key, want := range map[string]string{
			"Access-Control-Allow-Origin":      "https://example.com",
			"Access-Control-Allow-Credentials": "true",
			"Access-Control-Allow-Methods":     "GET",
			"Access-Control-Allow-Headers":     "X-Callback",
		} {
			if got := ctx.ResponseHeaders().Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
	})
}

func TestCorsVaryWildcardCollapsesValues(t *testing.T) {
	for _, existing := range [][]string{
		{"Accept-Encoding", "*"},
		{"*", "Accept-Encoding"},
		{"Accept-Encoding, *, User-Agent"},
	} {
		ctx := createTestContext(http.MethodGet, "https://example.com")
		for _, value := range existing {
			ctx.ResponseHeaders().Add("Vary", value)
		}
		CorsMiddleware(&Cors{Origin: true}, ctx, func(error) {})
		values := ctx.ResponseHeaders().Values("Vary")
		if !slices.Equal(values, []string{"*"}) {
			t.Fatalf("existing Vary %q became %q, want [*]", existing, values)
		}
	}
}

func TestCorsVaryPreservesMultipleValues(t *testing.T) {
	for _, test := range []struct {
		current []string
		want    string
	}{
		{nil, "Origin"},
		{[]string{""}, "Origin"},
		{[]string{"Accept-Encoding", "User-Agent"}, "Accept-Encoding, User-Agent, Origin"},
		{[]string{" Origin , Origin, Accept ", "\tUser-Agent,, Accept"}, "Origin, Accept, User-Agent"},
	} {
		ctx := createTestContext(http.MethodGet, "https://example.com")
		for _, line := range test.current {
			ctx.ResponseHeaders().Add("Vary", line)
		}
		CorsMiddleware(&Cors{Origin: true}, ctx, func(error) {})
		if got := ctx.ResponseHeaders().Values("Vary"); !slices.Equal(got, []string{test.want}) {
			t.Errorf("merging Vary %q yielded %q, want %q", test.current, got, test.want)
		}
	}
}

func TestCorsMiddlewareWrapperSharedOptions(t *testing.T) {
	for name, options := range map[string]*Cors{
		"defaults": {},
		"slices": {
			Methods: []string{"GET", "POST"}, AllowedHeaders: []string{"X-Allowed"},
			ExposedHeaders: []string{"X-Exposed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var workers sync.WaitGroup
			start := make(chan struct{})
			for range 16 {
				workers.Go(func() {
					<-start
					middleware := MiddlewareWrapper(options)
					for _, method := range []string{http.MethodGet, http.MethodOptions} {
						ctx := createTestContext(method, "https://example.com")
						middleware(ctx, func(error) { _, _ = ctx.Write(nil) })
						wantStatus := http.StatusOK
						if method == http.MethodOptions {
							wantStatus = http.StatusNoContent
						}
						if got := ctx.Response().(*httptest.ResponseRecorder).Code; got != wantStatus {
							t.Errorf("%s status=%d, want %d", method, got, wantStatus)
						}
						if got := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin"); got != "*" {
							t.Errorf("default origin=%q, want *", got)
						}
					}
				})
			}
			close(start)
			workers.Wait()
			if options.Origin != nil || options.OptionsSuccessStatus != 0 || (name == "defaults" && options.Methods != nil) {
				t.Fatal("middleware initialization wrote defaults into shared options")
			}
			if name == "slices" && (!slices.Equal(options.Methods.([]string), []string{"GET", "POST"}) ||
				!slices.Equal(options.AllowedHeaders.([]string), []string{"X-Allowed"}) ||
				!slices.Equal(options.ExposedHeaders.([]string), []string{"X-Exposed"})) {
				t.Fatal("middleware changed shared configuration slices")
			}
		})
	}
}

func TestCorsMiddlewareWrapperReadsOptionsPerRequest(t *testing.T) {
	options := &Cors{}
	middleware := MiddlewareWrapper(options)
	for _, origin := range []string{"https://first.example", "https://second.example"} {
		options.Origin = origin
		ctx := createTestContext(http.MethodGet, origin)
		middleware(ctx, func(error) { _, _ = ctx.Write(nil) })
		if got := ctx.ResponseHeaders().Get("Access-Control-Allow-Origin"); got != origin {
			t.Fatalf("origin=%q, want updated option %q", got, origin)
		}
	}
}

func TestCorsOriginCancellationStopsResponseAccess(t *testing.T) {
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(requestContext)
	request.Header.Set("Origin", "https://example.com")
	writer := httptest.NewRecorder()
	ctx := NewHttpContext(writer, request)
	options := &Cors{Origin: func(string) bool {
		cancel()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("origin callback could not wait for request cancellation")
		}
		return true
	}}
	CorsMiddleware(options, ctx, func(error) { t.Error("canceled CORS continued to the next middleware") })
	if len(writer.Header()) != 0 {
		t.Errorf("CORS modified response headers after cancellation: %v", writer.Header())
	}
}

func TestCorsReleasesResponseBeforeNext(t *testing.T) {
	ctx := createTestContext(http.MethodGet, "https://example.com")
	called := false
	CorsMiddleware(&Cors{Origin: "*"}, ctx, func(error) {
		called = true
		ctx.Flush()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Error("middleware continuation waited for CORS response ownership")
		}
	})
	if !called {
		t.Fatal("CORS did not continue an active request")
	}
}

func TestCorsVaryDeduplicatesCaseInsensitively(t *testing.T) {
	ctx := createTestContext(http.MethodGet, "https://example.com")
	ctx.ResponseHeaders().Set("Vary", "origin")
	CorsMiddleware(&Cors{Origin: []string{"https://example.com"}}, ctx, func(error) {})
	if got := ctx.ResponseHeaders().Get("Vary"); got != "origin" {
		t.Fatalf("Vary=%q, want %q", got, "origin")
	}
}
