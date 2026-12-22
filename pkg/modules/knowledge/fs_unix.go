//go:build unix

package knowledge

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func atomicWriteInDirRoot(dirRoot *os.Root, _, baseName string, data []byte) error {
	dirFile, err := dirRoot.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()
	dirFD := int(dirFile.Fd())
	tmp, tmpName, err := createTempWithRetry(func(cand string) (*os.File, bool, error) {
		fd, oErr := unix.Openat(dirFD, cand, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
		if oErr != nil {
			return nil, errors.Is(oErr, unix.EEXIST), oErr
		}
		return os.NewFile(uintptr(fd), cand), false, nil
	})
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
		runtime.KeepAlive(dirFile)
	}()
	if err := writeSyncClose(tmp, data); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, tmpName, dirFD, baseName); err != nil {
		return err
	}
	renamed = true
	return nil
}
