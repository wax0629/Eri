//go:build !unix

package model

import (
	"errors"
	"fmt"
	"os"
)

func openReplayFileNoFollow(cleanPath string) (*os.File, error) {
	if info, err := os.Lstat(cleanPath); err == nil {
		if err := validateRegularNonSymlink(cleanPath, info); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat recording file %s: %w", cleanPath, err)
	}
	// #nosec G304 -- cleanPath is a caller-selected replay file verified before any truncation.
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_RDWR, privateFilePerm)
	if err != nil {
		return nil, fmt.Errorf("open recording file %s: %w", cleanPath, err)
	}
	return f, nil
}
