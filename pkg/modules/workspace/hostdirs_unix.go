//go:build unix

package workspace

import (
	"errors"
	"fmt"
	"syscall"
)

func classifyHostPlatformErr(err error) error {
	switch {
	case errors.Is(err, syscall.EROFS):
		return fmt.Errorf("%w: %w", ErrPermissionDenied, err)
	case errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("%w: %w", ErrNotDirectory, err)
	case errors.Is(err, syscall.ENAMETOOLONG),
		errors.Is(err, syscall.ELOOP),
		errors.Is(err, syscall.EINVAL):
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	default:
		return nil
	}
}
