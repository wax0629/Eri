//go:build windows

package workspace

import (
	"errors"
	"fmt"
	"syscall"
)

const (
	winErrWriteProtect        syscall.Errno = 19
	winErrInvalidName         syscall.Errno = 123
	winErrFilenameExcedRange  syscall.Errno = 206
	winErrDirectory           syscall.Errno = 267
	winErrCantResolveFilename syscall.Errno = 1921
)

func classifyHostPlatformErr(err error) error {
	switch {
	case errors.Is(err, winErrWriteProtect):
		return fmt.Errorf("%w: %w", ErrPermissionDenied, err)
	case errors.Is(err, winErrDirectory):
		return fmt.Errorf("%w: %w", ErrNotDirectory, err)
	case errors.Is(err, winErrInvalidName),
		errors.Is(err, winErrFilenameExcedRange),
		errors.Is(err, winErrCantResolveFilename):
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	default:
		return nil
	}
}
