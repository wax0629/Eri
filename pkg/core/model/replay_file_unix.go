//go:build unix

package model

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func openReplayFileNoFollow(cleanPath string) (*os.File, error) {
	// #nosec G304 -- cleanPath is a caller-selected replay file opened atomically with O_NOFOLLOW and 0600 permissions.
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, privateFilePerm)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.EMLINK) {
			return nil, fmt.Errorf("%w: %s: %w", ErrInsecureCredentialFile, cleanPath, err)
		}
		return nil, fmt.Errorf("open recording file %s: %w", cleanPath, err)
	}
	return f, nil
}
