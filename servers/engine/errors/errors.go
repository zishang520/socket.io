// Package errors defines error values and helpers for Engine.IO server and transport implementations.
package errors

import (
	"errors"
	"fmt"
)

var (
	ErrTransportFailure = errors.New("transport failure")

	ErrUnsupportedTransport    = errors.New("unsupported transport name")
	ErrTransportNotImplemented = errors.New("transport creation not implemented")
	ErrInvalidHeartbeat        = errors.New("invalid heartbeat direction")
)

func NewTransportError(reason string, description error) error {
	if description == nil {
		return fmt.Errorf("%w: %s", ErrTransportFailure, reason)
	}
	return fmt.Errorf("%w: %s (%w)", ErrTransportFailure, reason, description)
}
