//go:build !unix

package knowledge

import (
	"errors"
	"os"
	"path/filepath"
)

func atomicWriteInDirRoot(dirRoot *os.Root, dirPath, baseName string, data []byte) error {
	tmp, tmpName, err := createTempWithRetry(func(cand string) (*os.File, bool, error) {
		f, oErr := dirRoot.OpenFile(cand, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		return f, errors.Is(oErr, os.ErrExist), oErr
	})
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = dirRoot.Remove(tmpName)
		}
	}()
	if err := writeSyncClose(tmp, data); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(dirPath, tmpName), filepath.Join(dirPath, baseName)); err != nil {
		return err
	}
	renamed = true
	return nil
}
