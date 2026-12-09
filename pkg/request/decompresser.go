package request

import (
	"bufio"
	"compress/flate"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// Keep decoder buffers reusable without pooling the response's exposed Closer.
var deflateDecoderPool = sync.Pool{New: func() any {
	return &deflateDecoder{input: bufio.NewReader(nil)}
}}

type deflateDecoder struct {
	input              *bufio.Reader
	zlib, raw, current io.ReadCloser
}

type deflateReader struct {
	mu      sync.Mutex
	closed  atomic.Bool
	decoder *deflateDecoder
	body    io.ReadCloser
}

func decompressDeflate(r io.ReadCloser) (io.ReadCloser, error) {
	decoder := deflateDecoderPool.Get().(*deflateDecoder)
	reader := &deflateReader{decoder: decoder, body: r}
	decoder.input.Reset(r)
	header, err := decoder.input.Peek(2)
	if err != nil {
		if err == io.EOF && len(header) != 0 {
			err = io.ErrUnexpectedEOF
		}
		_ = reader.Close()
		if err == io.EOF {
			return nil, err
		}
		return nil, fmt.Errorf("deflate: %w", err)
	}
	// RFC 1950 CMF/FLG identify the standard HTTP deflate wrapper. Peek keeps
	// the original bytes intact for older servers that send a raw flate stream.
	wrapped := header[0]&15 == 8 && header[0]>>4 <= 7 && (int(header[0])<<8|int(header[1]))%31 == 0
	if wrapped {
		if decoder.zlib == nil {
			decoder.zlib, err = zlib.NewReader(decoder.input)
		} else {
			err = decoder.zlib.(zlib.Resetter).Reset(decoder.input, nil)
		}
		decoder.current = decoder.zlib
	} else {
		if decoder.raw == nil {
			decoder.raw = flate.NewReader(decoder.input)
		} else {
			err = decoder.raw.(flate.Resetter).Reset(decoder.input, nil)
		}
		decoder.current = decoder.raw
	}
	if err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("deflate: %w", err)
	}
	return reader, nil
}

func (r *deflateReader) Read(data []byte) (int, error) {
	if r.closed.Load() {
		return 0, io.EOF
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.decoder == nil {
		return 0, io.EOF
	}
	n, err := r.decoder.current.Read(data)
	if err != nil && err != io.EOF {
		// Resty treats an exact io.ErrUnexpectedEOF as an empty response.
		// Keep the compression error and its errors.Is identity instead.
		err = fmt.Errorf("deflate: %w", err)
	}
	return n, err
}

func (r *deflateReader) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	// Interrupt a blocked network read before waiting for exclusive decoder use.
	bodyErr := r.body.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	decoder := r.decoder
	r.decoder = nil
	if decoder == nil {
		return bodyErr
	}
	var err error
	if decoder.current != nil {
		err = decoder.current.Close()
	}
	r.body = nil
	decoder.current = nil
	decoder.input.Reset(nil)
	deflateDecoderPool.Put(decoder)
	return errors.Join(err, bodyErr)
}

// Create Brotli decompress logic
func decompressBrotli(r io.ReadCloser) (io.ReadCloser, error) {
	br := &brotliReader{s: r, r: brotli.NewReader(r)}
	return br, nil
}

type brotliReader struct {
	s io.ReadCloser
	r *brotli.Reader
}

func (b *brotliReader) Read(p []byte) (n int, err error) {
	return b.r.Read(p)
}

func (b *brotliReader) Close() error {
	return b.s.Close()
}

// Create Zstandard decompress logic
func decompressZstd(r io.ReadCloser) (io.ReadCloser, error) {
	zr, err := zstd.NewReader(r)
	if err != nil {
		return nil, err
	}
	z := &zstdReader{s: r, r: zr}
	return z, nil
}

type zstdReader struct {
	s io.ReadCloser
	r *zstd.Decoder
}

func (b *zstdReader) Read(p []byte) (n int, err error) {
	return b.r.Read(p)
}

func (b *zstdReader) Close() error {
	err := b.s.Close()
	b.r.Close()
	return err
}
