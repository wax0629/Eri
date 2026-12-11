package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// SchedulerLockFileName is the OS-level exclusive lock file guarding single-scheduler ownership per ERI_HOME.
	SchedulerLockFileName = "runtime.lock"
	// ServerEndpointFileName stores the active eri serve local HTTP endpoint metadata (mode 0600).
	ServerEndpointFileName = "server.json"

	schedulerDirPerm  = 0o700
	schedulerFilePerm = 0o600
)

// ErrSchedulerLocked indicates another active scheduler process already holds runtime.lock for this ERI_HOME.
var ErrSchedulerLocked = errors.New("runtime home is locked by another active scheduler")

type lockOwnerRecord struct {
	PID        int       `json:"pid"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// SchedulerLock holds an OS-level exclusive file lock guaranteeing at most one active
// scheduler process (eri serve or standalone eri run) operates on a given ERI_HOME.
// The OS kernel automatically releases the lock if the owning process terminates abruptly.
type SchedulerLock struct {
	mu       sync.Mutex
	path     string
	file     *os.File
	released bool
	borrowed bool
}

// AcquireSchedulerLock acquires the non-blocking exclusive scheduler lock at <homeDir>/runtime.lock.
// It fails fast with ErrSchedulerLocked if another live process already owns the lock.
func AcquireSchedulerLock(homeDir string) (*SchedulerLock, error) {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty home directory", ErrInvalidHome)
	}
	cleanHome, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return nil, fmt.Errorf("%w: resolve home directory: %w", ErrInvalidHome, err)
	}
	if err := os.MkdirAll(cleanHome, schedulerDirPerm); err != nil {
		return nil, fmt.Errorf("create home directory %s: %w", cleanHome, err)
	}
	lockPath := filepath.Join(cleanHome, SchedulerLockFileName)
	//nolint:gosec // lockPath is always constructed internally as <cleanHome>/runtime.lock.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, schedulerFilePerm)
	if err != nil {
		return nil, fmt.Errorf("open scheduler lock %s: %w", lockPath, err)
	}
	if err := tryLockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrSchedulerLocked) {
			return nil, describeLockContention(cleanHome, lockPath)
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	rec, err := json.Marshal(lockOwnerRecord{PID: os.Getpid(), AcquiredAt: time.Now().UTC()})
	if err == nil {
		rec = append(rec, '\n')
		_ = f.Truncate(0)
		_, _ = f.Seek(0, 0)
		_, _ = f.Write(rec)
		_ = f.Sync()
	}
	return &SchedulerLock{path: lockPath, file: f}, nil
}

func describeLockContention(homeDir, lockPath string) error {
	if ep, err := ReadServerEndpoint(homeDir); err == nil && ep.Addr != "" {
		return fmt.Errorf("%w: active eri serve at http://%s (pid=%d); connect via local HTTP API or stop it first", ErrSchedulerLocked, ep.Addr, ep.PID)
	}
	//nolint:gosec // lockPath is always constructed internally as <cleanHome>/runtime.lock.
	if raw, err := os.ReadFile(lockPath); err == nil {
		var owner lockOwnerRecord
		if json.Unmarshal(raw, &owner) == nil && owner.PID > 0 {
			return fmt.Errorf("%w: held by pid=%d; wait for it to finish or run `eri serve` for concurrent CLI submissions", ErrSchedulerLocked, owner.PID)
		}
	}
	return fmt.Errorf("%w: wait for active process to finish or run `eri serve`", ErrSchedulerLocked)
}

// Path returns the filesystem path of the acquired lock file.
func (l *SchedulerLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release idempotently unlocks and closes the underlying lock file handle.
// It intentionally preserves the lock file path on disk to avoid POSIX unlink inode races.
func (l *SchedulerLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.file == nil {
		l.released = true
		return nil
	}
	l.released = true
	l.borrowed = false
	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

// matchesHomeDir validates under l.mu that l holds an active open file handle pointing
// to the same underlying lock file as <homeDir>/runtime.lock.
func (l *SchedulerLock) matchesHomeDir(homeDir string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.file == nil {
		return fmt.Errorf("%w: injected scheduler lock has already been released", ErrInvalidConfig)
	}
	openInfo, err := l.file.Stat()
	if err != nil {
		return fmt.Errorf("%w: stat injected scheduler lock handle: %w", ErrInvalidConfig, err)
	}
	expectedPath := filepath.Join(homeDir, SchedulerLockFileName)
	targetInfo, err := os.Stat(expectedPath)
	if err != nil {
		return fmt.Errorf("%w: scheduler lock does not belong to home %q: %w", ErrInvalidConfig, homeDir, err)
	}
	if !os.SameFile(openInfo, targetInfo) {
		return fmt.Errorf("%w: scheduler lock %q does not match home %q", ErrInvalidConfig, l.path, homeDir)
	}
	return nil
}

// borrow atomically claims exclusive runtime usage of an externally owned SchedulerLock.
func (l *SchedulerLock) borrow() error {
	if l == nil {
		return fmt.Errorf("%w: injected scheduler lock is nil", ErrSchedulerLocked)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.file == nil {
		return fmt.Errorf("%w: injected scheduler lock has been released", ErrSchedulerLocked)
	}
	if l.borrowed {
		return fmt.Errorf("%w: injected scheduler lock is already in use by another active runtime", ErrSchedulerLocked)
	}
	l.borrowed = true
	return nil
}

// releaseBorrow ends exclusive runtime usage without releasing the caller's underlying file lock.
func (l *SchedulerLock) releaseBorrow() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.borrowed = false
	l.mu.Unlock()
}

// ServerEndpoint describes a running local eri serve instance persisted in <homeDir>/server.json.
type ServerEndpoint struct {
	PID        int       `json:"pid"`
	Addr       string    `json:"addr"`
	InstanceID string    `json:"instance_id,omitempty"`
	StartedAt  time.Time `json:"started_at"`
}

// WriteServerEndpoint atomically writes <homeDir>/server.json with mode 0600.
func WriteServerEndpoint(homeDir string, ep ServerEndpoint) error {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return fmt.Errorf("%w: empty home directory", ErrInvalidHome)
	}
	ep.Addr = strings.TrimSpace(ep.Addr)
	if ep.PID <= 0 || ep.Addr == "" {
		return fmt.Errorf("%w: server endpoint requires positive pid and non-empty addr", ErrInvalidConfig)
	}
	if ep.StartedAt.IsZero() {
		ep.StartedAt = time.Now().UTC()
	} else {
		ep.StartedAt = ep.StartedAt.UTC()
	}

	cleanHome, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return fmt.Errorf("%w: resolve home directory: %w", ErrInvalidHome, err)
	}
	if err := os.MkdirAll(cleanHome, schedulerDirPerm); err != nil {
		return fmt.Errorf("create home directory %s: %w", cleanHome, err)
	}
	raw, err := json.MarshalIndent(ep, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", ServerEndpointFileName, err)
	}
	raw = append(raw, '\n')

	target := filepath.Join(cleanHome, ServerEndpointFileName)
	tmp, err := os.CreateTemp(cleanHome, "."+ServerEndpointFileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp %s: %w", ServerEndpointFileName, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(schedulerFilePerm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp %s: %w", ServerEndpointFileName, err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp %s: %w", ServerEndpointFileName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp %s: %w", ServerEndpointFileName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp %s: %w", ServerEndpointFileName, err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename %s: %w", target, err)
	}
	renamed = true
	return nil
}

// ReadServerEndpoint reads and validates <homeDir>/server.json.
func ReadServerEndpoint(homeDir string) (ServerEndpoint, error) {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return ServerEndpoint{}, fmt.Errorf("%w: empty home directory", ErrInvalidHome)
	}
	target := filepath.Join(filepath.Clean(trimmed), ServerEndpointFileName)
	raw, err := os.ReadFile(target)
	if err != nil {
		return ServerEndpoint{}, err
	}
	var ep ServerEndpoint
	if err := json.Unmarshal(raw, &ep); err != nil {
		return ServerEndpoint{}, fmt.Errorf("%w: decode %s: %w", ErrInvalidConfig, ServerEndpointFileName, err)
	}
	ep.Addr = strings.TrimSpace(ep.Addr)
	if ep.PID <= 0 || ep.Addr == "" {
		return ServerEndpoint{}, fmt.Errorf("%w: invalid %s payload", ErrInvalidConfig, ServerEndpointFileName)
	}
	return ep, nil
}

// RemoveServerEndpoint removes <homeDir>/server.json when expectedPID <= 0 or matches the recorded PID.
func RemoveServerEndpoint(homeDir string, expectedPID int) error {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return nil
	}
	target := filepath.Join(filepath.Clean(trimmed), ServerEndpointFileName)
	if expectedPID > 0 {
		ep, err := ReadServerEndpoint(trimmed)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err == nil && ep.PID != expectedPID {
			return nil
		}
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
