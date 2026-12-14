//go:build unix

package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"

	"golang.org/x/sys/unix"
)

const maxTempCreateAttempts = 32

// openRegularFileNoBlock opens a canonical, symlink-free relative path inside root without
// blocking on special files such as FIFOs (O_NONBLOCK) and without following a concurrently
// swapped final symlink (O_NOFOLLOW).
func openRegularFileNoBlock(root *os.Root, canonRel string) (*os.File, error) {
	parentRel := path.Dir(canonRel)
	baseName := path.Base(canonRel)

	dirFile, err := root.Open(parentRel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()

	dirFD := int(dirFile.Fd())
	fd, err := unix.Openat(dirFD, baseName, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	runtime.KeepAlive(dirFile)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT):
			return nil, fmt.Errorf("%w: %s", os.ErrNotExist, canonRel)
		case errors.Is(err, unix.ELOOP):
			return nil, fmt.Errorf("%w: target %s changed to symlink concurrently", ErrPathEscape, canonRel)
		case errors.Is(err, unix.ENOTDIR):
			return nil, fmt.Errorf("%w: %s", ErrNotDirectory, canonRel)
		case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENXIO):
			return nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, canonRel)
		default:
			return nil, &os.PathError{Op: "openat", Path: canonRel, Err: err}
		}
	}
	return os.NewFile(uintptr(fd), canonRel), nil
}

// atomicWriteSyncedInRoot atomically writes data to canonRel while keeping temp-file creation,
// sync, rename replacement, and failure cleanup anchored to the same os.Root-opened parent
// directory descriptor (eliminating CWE-367 parent-swap TOCTOU races).
func atomicWriteSyncedInRoot(root *os.Root, _ string, canonRel string, data []byte, perm os.FileMode) (retErr error) {
	parentRel := path.Dir(canonRel)
	baseName := path.Base(canonRel)

	dirFile, err := root.Open(parentRel)
	if err != nil {
		return fmt.Errorf("open parent directory %s: %w", parentRel, err)
	}
	defer func() { _ = dirFile.Close() }()

	dirInfo, err := dirFile.Stat()
	if err != nil {
		return fmt.Errorf("stat parent directory %s: %w", parentRel, err)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("%w: parent %s is not a directory", ErrNotDirectory, parentRel)
	}

	dirFD := int(dirFile.Fd())
	var (
		tmpFD   int
		tmpName string
	)
	for attempt := 0; attempt < maxTempCreateAttempts; attempt++ {
		suffix, err := randomTempSuffix()
		if err != nil {
			return fmt.Errorf("generate temp filename: %w", err)
		}
		candidate := ".eri-tmp-" + suffix
		fd, openErr := unix.Openat(
			dirFD,
			candidate,
			unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC,
			uint32(perm&os.ModePerm),
		)
		if openErr == nil {
			tmpFD = fd
			tmpName = candidate
			break
		}
		if errors.Is(openErr, unix.EEXIST) {
			continue
		}
		return fmt.Errorf("create temp file in %s: %w", parentRel, openErr)
	}
	if tmpName == "" {
		return fmt.Errorf("create temp file in %s: exhausted unique filename attempts", parentRel)
	}

	tmp := os.NewFile(uintptr(tmpFD), tmpName)
	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = unix.Unlinkat(dirFD, tmpName, 0)
		}
		runtime.KeepAlive(dirFile)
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

	if err := unix.Renameat(dirFD, tmpName, dirFD, baseName); err != nil {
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
