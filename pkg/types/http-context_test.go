package types

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHttpContext(t *testing.T) {
	t.Run("WriteOnce", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := NewHttpContext(rec, req)
		t.Cleanup(ctx.Flush)

		payload := []byte("hello")
		n, err := ctx.Write(payload)
		if err != nil {
			t.Fatalf("first write failed unexpectedly: %v", err)
		}
		if n != len(payload) {
			t.Fatalf("expected to write %d bytes, but wrote %d", len(payload), n)
		}

		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("expected body to be %q, got %q", payload, rec.Body.Bytes())
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected status %d, got %d", http.StatusOK, rec.Code)
		}

		_, err = ctx.Write([]byte("world"))
		if !errors.Is(err, ErrResponseAlreadyWritten) {
			t.Fatalf("expected second write to fail with %q, got %v", ErrResponseAlreadyWritten, err)
		}

		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("body should not change after second write, got %q", rec.Body.Bytes())
		}
	})

	t.Run("QueryParsing", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test?foo=bar&foo=baz&x=1", nil)
		ctx := NewHttpContext(httptest.NewRecorder(), req)
		t.Cleanup(ctx.Flush)

		expectedSingle := "baz"
		if val := ctx.Query().Peek("foo"); val != expectedSingle {
			t.Errorf("expected Get(\"foo\") to be %q, got %q", expectedSingle, val)
		}

		expectedMulti := []string{"bar", "baz"}
		if vals, ok := ctx.Query().Gets("foo"); !ok || !reflect.DeepEqual(vals, expectedMulti) {
			t.Errorf("expected Gets(\"foo\") to be %v, got %v", expectedMulti, vals)
		}
	})

	t.Run("MultipleResponseHeaders", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := NewHttpContext(rec, req)
		t.Cleanup(ctx.Flush)

		cookies := []string{"a=1", "b=2"}
		rec.Header().Set("X-Keep", "original")
		headers := ctx.ResponseHeaders()
		for _, cookie := range cookies {
			headers.Add("Set-Cookie", cookie)
		}
		headers.Add("x-multi", "first")
		headers.Add("X-Multi", "second")

		if _, err := ctx.Write([]byte("ok")); err != nil {
			t.Fatalf("write failed unexpectedly: %v", err)
		}

		actualCookies := rec.Header()["Set-Cookie"]
		if !reflect.DeepEqual(actualCookies, cookies) {
			t.Fatalf("expected Set-Cookie headers %v, got %v", cookies, actualCookies)
		}
		if got := rec.Header().Values("X-Multi"); !reflect.DeepEqual(got, []string{"first", "second"}) {
			t.Errorf("expected canonicalized headers in order, got %v", got)
		}
		if got := rec.Header().Get("X-Keep"); got != "original" {
			t.Errorf("response headers lost an existing value: %q", got)
		}
	})

	t.Run("FlushIdempotent", func(t *testing.T) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Flush panicked on second call: %v", r)
			}
		}()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := NewHttpContext(rec, req)
		t.Cleanup(ctx.Flush)

		ctx.Flush()
		ctx.Flush()
	})

	t.Run("RequestHelpers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/foo/bar", nil)
		req.Header.Set("User-Agent", "GoTest")
		ctx := NewHttpContext(httptest.NewRecorder(), req)
		t.Cleanup(ctx.Flush)

		testCases := []struct {
			name     string
			actual   any
			expected any
		}{
			{"Method", ctx.Method(), http.MethodPost},
			{"UserAgent", ctx.UserAgent(), "GoTest"},
			{"IsSecure", ctx.Secure(), false},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				if !reflect.DeepEqual(tc.actual, tc.expected) {
					t.Errorf("expected %v, but got %v", tc.expected, tc.actual)
				}
			})
		}
	})

	t.Run("ConcurrentWriteSafety", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := NewHttpContext(rec, req)
		t.Cleanup(ctx.Flush)

		var (
			wg                   sync.WaitGroup
			goroutineCount       = 20
			successCount         int32
			expectedFailureCount int32
			winningStatus        atomic.Int32
		)

		wg.Add(goroutineCount)
		for i := range goroutineCount {
			go func() {
				defer wg.Done()
				status := http.StatusBadRequest + i
				_, err := ctx.WriteResponse(status, []byte(strconv.Itoa(status)))
				if err == nil {
					winningStatus.Store(int32(status))
					atomic.AddInt32(&successCount, 1)
				} else if errors.Is(err, ErrResponseAlreadyWritten) {
					atomic.AddInt32(&expectedFailureCount, 1)
				} else {
					t.Errorf("received unexpected error from Write: %v", err)
				}
			}()
		}
		wg.Wait()

		if successCount != 1 {
			t.Errorf("expected exactly 1 successful write, but got %d", successCount)
		}
		if expectedFailureCount != int32(goroutineCount-1) {
			t.Errorf("expected %d repeated-write errors, but got %d", goroutineCount-1, expectedFailureCount)
		}
		if rec.Code != int(winningStatus.Load()) {
			t.Errorf("response status = %d, want winning status %d", rec.Code, winningStatus.Load())
		}
		expectedBody := strconv.Itoa(int(winningStatus.Load()))
		if body := rec.Body.String(); body != expectedBody {
			t.Errorf("expected final body to be %q, but got %q", expectedBody, body)
		}
	})

	t.Run("NilRequest", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected panic for nil request")
			}
			if !errors.Is(r.(error), ErrNilRequest) {
				t.Fatalf("expected ErrNilRequest, got %v", r)
			}
		}()
		NewHttpContext(httptest.NewRecorder(), nil)
	})

	t.Run("NilResponseWriter", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected panic for nil response writer")
			}
			if !errors.Is(r.(error), ErrNilResponseWriter) {
				t.Fatalf("expected ErrNilResponseWriter, got %v", r)
			}
		}()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		NewHttpContext(nil, req)
	})

	t.Run("InvalidStatusCode", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		ctx := NewHttpContext(rec, req)
		t.Cleanup(ctx.Flush)

		if _, err := ctx.WriteResponse(99, []byte("invalid")); !errors.Is(err, ErrInvalidStatusCode) {
			t.Errorf("expected ErrInvalidStatusCode for 99, got %v", err)
		}
		if _, err := ctx.WriteResponse(600, []byte("invalid")); !errors.Is(err, ErrInvalidStatusCode) {
			t.Errorf("expected ErrInvalidStatusCode for 600, got %v", err)
		}
		if ctx.IsDone() || rec.Body.Len() != 0 {
			t.Fatal("invalid status committed or wrote the response")
		}
		if _, err := ctx.WriteResponse(http.StatusCreated, []byte("created")); err != nil {
			t.Fatalf("valid response after invalid status failed: %v", err)
		}
		if rec.Code != http.StatusCreated || rec.Body.String() != "created" {
			t.Errorf("response = (%d, %q), want (201, created)", rec.Code, rec.Body.String())
		}
	})
}
