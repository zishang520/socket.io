package errors

import (
	"errors"
	"testing"
)

func TestNewTransportErrorWrapsSentinels(t *testing.T) {
	description := errors.New("connection reset")
	err := NewTransportError("polling", description)

	if !errors.Is(err, ErrTransportFailure) {
		t.Fatal("expected transport failure sentinel")
	}
	if !errors.Is(err, description) {
		t.Fatal("expected description error to be wrapped")
	}
}

func TestNewTransportErrorWithoutDescription(t *testing.T) {
	err := NewTransportError("overlap from client", nil)
	if !errors.Is(err, ErrTransportFailure) {
		t.Fatal("expected transport failure sentinel")
	}
	if got, want := err.Error(), "transport failure: overlap from client"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}
