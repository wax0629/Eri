package context

import "errors"

var (
	// ErrInvalidConfig indicates an invalid Engine or budget configuration.
	ErrInvalidConfig = errors.New("invalid context configuration")
	// ErrInvalidInput indicates invalid caller parameters passed to a context API.
	ErrInvalidInput = errors.New("invalid context input")
)
