//go:build !unix

package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
)

const maxTempCreateAttempts = 32

func openRegularFileNoBlock(root *os.Root, canonRel string) (*os.File, error) {
	return root.Open(canonRel)
}

func atomicWriteSyncedInRoot(root *os.Root, realRoot, canonRel string, data []byte, perm os.FileMode) (retErr error) {
	parentRel := path.Dir(canonRel)
	baseName := path.Base(canonRel)

	var (
		tmp    *os.File
		tmpRel string
	)
	for attempt := 0; attempt < maxTempCreateAttempts; attempt++ {
		suffix, err := randomTempSuffix()
		if err != nil {
			return fmt.Errorf("generate temp filename: %w", err)
		}
		name := ".eri-tmp-" + suffix
		candidateRel := name
		if parentRel != "." && parentRel != "" {
			candidateRel = path.Join(parentRel, name)
		}
		f, openErr := root.OpenFile(candidateRel, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if openErr == nil {
			tmp = f
			tmpRel = candidateRel
			break
		}
		if errors.Is(openErr, os.ErrExist) {
			continue
		}
		return fmt.Errorf("create temp file in %s: %w", parentRel, openErr)
	}
	if tmp == nil {
		return fmt.Errorf("create temp file in %s: exhausted unique filename attempts", parentRel)
	}

	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = root.Remove(tmpRel)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			return fmt.Errorf("write temp file: %w", err)
		}
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return fmt.Errorf("close temp file: %w", err)
	}
	closed = true

	tmpOS := filepath.Join(realRoot, filepath.FromSlash(tmpRel))
	dstOS := filepath.Join(realRoot, filepath.FromSlash(canonRel))
	if err := os.Rename(tmpOS, dstOS); err != nil {
		return fmt.Errorf("atomic replace %s: %w", baseName, err)
	}
	renamed = true
	return nil
}

func randomTempSuffix() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
