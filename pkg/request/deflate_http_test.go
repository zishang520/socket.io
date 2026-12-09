package request

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPClientRejectsTruncatedDeflate(t *testing.T) {
	encoded, err := hex.DecodeString(nodeDeflateVector)
	if err != nil {
		t.Fatal(err)
	}
	for _, drop := range []int{1, 4, 12} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "deflate")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(encoded[:len(encoded)-drop])
		}))
		client := NewHTTPClient()
		_, requestErr := client.Get(server.URL, &Options{})
		_ = client.Close()
		server.Close()
		if !errors.Is(requestErr, io.ErrUnexpectedEOF) {
			t.Errorf("truncated %d bytes: error=%v, want unexpected EOF", drop, requestErr)
		}
	}
}

func TestHTTPClientDeflateWithoutResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "deflate")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "100")
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	client := NewHTTPClient()
	defer func() { _ = client.Close() }()
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		response, err := client.Request(t.Context(), method, server.URL, &Options{})
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if data := response.Bytes(); len(data) != 0 {
			t.Fatalf("%s body=%q", method, data)
		}
	}
}

type deflateReadObserver struct {
	io.ReadCloser
	entered chan struct{}
	reads   atomic.Int32
}

func (b *deflateReadObserver) Read(data []byte) (int, error) {
	if b.reads.Add(1) == 2 {
		close(b.entered)
	}
	return b.ReadCloser.Read(data)
}

type deflateHTTPObserver struct {
	transport *http.Transport
	entered   chan struct{}
}

func (t *deflateHTTPObserver) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := t.transport.RoundTrip(r)
	if err == nil {
		response.Body = &deflateReadObserver{ReadCloser: response.Body, entered: t.entered}
	}
	return response, err
}

func TestHTTPDeflateCloseInterruptsReadBeforeReleasingDecoder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "deflate")
		_, _ = w.Write([]byte{0x78, 0x9c})
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	underlying := http.DefaultTransport.(*http.Transport).Clone()
	defer underlying.CloseIdleConnections()
	entered := make(chan struct{})
	client := NewHTTPClient(WithTransport(&deflateHTTPObserver{underlying, entered}))
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	response, err := client.Request(ctx, http.MethodGet, server.URL, &Options{})
	if err != nil {
		t.Fatal(err)
	}
	readDone := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, response.Body)
		readDone <- readErr
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("response body did not start its blocking read")
	}
	closeDone := make(chan struct{})
	go func() { _ = response.Body.Close(); close(closeDone) }()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Close waited for the decoder before interrupting the HTTP body")
	}
	select {
	case readErr := <-readDone:
		if readErr == nil {
			t.Fatal("unfinished compressed stream ended without an error")
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not release the response reader")
	}
}

const (
	nodeDeflateVector   = "789c3349494dcb492c49552828ca2fc94fcecf512848acccc94f4c01007abb09a6"
	legacyDeflateVector = "3249494dcb492c49552828ca2fc94fcecf512848acccc94f4c01040000ffff"
)

func TestHTTPClientStandardAndLegacyDeflate(t *testing.T) {
	// The standard vector is Node zlib.deflateSync of this Engine.IO payload.
	// The legacy vector is the previous Go polling server's raw-flate output.
	const payload = "4deflate protocol payload"
	for _, test := range []struct{ name, wire string }{
		{"node_zlib", nodeDeflateVector},
		{"legacy_go_raw", legacyDeflateVector},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := hex.DecodeString(test.wire)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", "deflate")
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write(encoded)
			}))
			defer server.Close()
			client := NewHTTPClient()
			defer func() { _ = client.Close() }()
			for range 3 {
				response, err := client.Get(server.URL, &Options{})
				if err != nil {
					t.Fatal(err)
				}
				if got := string(response.Bytes()); got != payload || response.CascadeError != nil {
					t.Fatalf("decoded=%q error=%v", got, response.CascadeError)
				}
			}
		})
	}
}

func TestDeflateReaderOwnershipAndErrors(t *testing.T) {
	for _, test := range []struct {
		name, wire string
		decodeErr  error
	}{
		{"standard", nodeDeflateVector, nil},
		{"legacy", legacyDeflateVector, nil},
		{"short_header", "78", io.ErrUnexpectedEOF},
		{"bad_checksum", nodeDeflateVector[:len(nodeDeflateVector)-2] + "00", zlib.ErrChecksum},
	} {
		t.Run(test.name, func(t *testing.T) {
			data, err := hex.DecodeString(test.wire)
			if err != nil {
				t.Fatal(err)
			}
			closed := 0
			closeErr := errors.New("source close failed")
			body := &mockReadCloser{Reader: bytes.NewReader(data), CloseFunc: func() error { closed++; return closeErr }}
			reader, decodeErr := decompressDeflate(body)
			if decodeErr == nil {
				_, decodeErr = io.Copy(io.Discard, reader)
				if err := reader.Close(); !errors.Is(err, closeErr) {
					t.Fatalf("Close=%v, want source error", err)
				}
				if err := reader.Close(); err != nil {
					t.Fatalf("second Close=%v", err)
				}
			}
			if !errors.Is(decodeErr, test.decodeErr) || closed != 1 {
				t.Fatalf("decode error=%v want=%v source closes=%d", decodeErr, test.decodeErr, closed)
			}
		})
	}
}

func TestDeflateRepeatedCloseDoesNotCloseNextResponse(t *testing.T) {
	data, err := hex.DecodeString(nodeDeflateVector)
	if err != nil {
		t.Fatal(err)
	}
	first, err := decompressDeflate(io.NopCloser(bytes.NewReader(data)))
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	closed := 0
	second, err := decompressDeflate(&mockReadCloser{Reader: bytes.NewReader(data), CloseFunc: func() error { closed++; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	if closed != 0 {
		t.Fatal("an old response closed the next response's body")
	}
	payload, readErr := io.ReadAll(second)
	closeErr := second.Close()
	if readErr != nil || closeErr != nil || closed != 1 || string(payload) != "4deflate protocol payload" {
		t.Fatalf("payload=%q read=%v close=%v source closes=%d", payload, readErr, closeErr, closed)
	}
}

func BenchmarkHTTPDeflateDecode(b *testing.B) {
	for _, test := range []struct{ name, wire string }{
		{"standard_zlib", nodeDeflateVector},
		{"legacy_raw", legacyDeflateVector},
	} {
		b.Run(test.name, func(b *testing.B) {
			data, err := hex.DecodeString(test.wire)
			if err != nil {
				b.Fatal(err)
			}
			client := NewHTTPClient()
			b.Cleanup(func() { _ = client.Close() })
			decode := client.client.ContentDecompressers()["deflate"]
			b.ReportAllocs()
			for b.Loop() {
				reader, err := decode(io.NopCloser(bytes.NewReader(data)))
				if err != nil {
					b.Fatal(err)
				}
				_, err = io.Copy(io.Discard, reader)
				closeErr := reader.Close()
				if err != nil || closeErr != nil {
					b.Fatalf("read=%v close=%v", err, closeErr)
				}
			}
		})
	}
}
