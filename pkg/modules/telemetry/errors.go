package telemetry

import "errors"

var (
	// ErrInvalidConfig indicates an invalid Recorder, migration, or ModuleOption configuration.
	ErrInvalidConfig = errors.New("invalid telemetry configuration")
	// ErrInvalidInput indicates invalid caller parameters passed to a telemetry API.
	ErrInvalidInput = errors.New("invalid telemetry input")
	// ErrNotFound indicates the requested wire call or content chunk does not exist.
	ErrNotFound = errors.New("telemetry record not found")
	// ErrRecorderClosed indicates an operation was attempted after Recorder.Close.
	ErrRecorderClosed = errors.New("telemetry recorder is closed")
	// ErrCorruptSnapshot indicates a persisted wire call could not be reconstructed consistently
	// from its manifest blocks and content chunks.
	ErrCorruptSnapshot = errors.New("corrupt telemetry snapshot")
)
