package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// configFileIOMu serializes in-process config reads (models.json / auth.json) against
// atomic rename replacement so concurrent Open/Reload calls on Windows do not collide
// with os.Rename on an open read handle.
var configFileIOMu sync.RWMutex

const (
	privateDirPerm  os.FileMode = 0o700
	privateFilePerm os.FileMode = 0o600
	configFilePerm  os.FileMode = 0o600

	maskLiteral       = "****"
	maskPrefixRunes   = 3
	maskSuffixRunes   = 4
	minPartialMaskLen = 16
)

var (
	// ErrInvalidEnvPlaceholder indicates malformed ${ENV_VAR} syntax in a credential value.
	ErrInvalidEnvPlaceholder = errors.New("invalid environment variable placeholder")
	// ErrMissingEnvVar indicates a referenced ${ENV_VAR} is unset or empty.
	ErrMissingEnvVar = errors.New("referenced environment variable is unset or empty")
	// ErrInsecureCredentialFile indicates auth.json is a symlink, directory, non-regular file, or has unsafe permissions.
	ErrInsecureCredentialFile = errors.New("insecure credential file")
)

// MaskSecret returns a redacted representation of a secret suitable for HTTP responses and UI display.
// Empty secrets return "", short secrets (< 16 runes) are fully masked as "****" without exposing any
// plaintext fragments, and longer secrets expose only the first 3 and last 4 runes (e.g. "sk-****9a2b").
func MaskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	runes := []rune(secret)
	if len(runes) < minPartialMaskLen {
		return maskLiteral
	}
	return string(runes[:maskPrefixRunes]) + maskLiteral + string(runes[len(runes)-maskSuffixRunes:])
}

func atomicWriteJSON(path string, payload any, perm os.FileMode, isPrivate bool) error {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", filepath.Base(path), err)
	}
	raw = append(raw, '\n')
	return atomicWriteFile(path, raw, perm, isPrivate)
}

// createExclusiveJSON atomically creates path only if it does not yet exist.
// It returns (true, nil) when this caller created the file, or (false, nil) when
// another concurrent creator already published path (never overwriting existing data).
func createExclusiveJSON(path string, payload any, perm os.FileMode, isPrivate bool) (bool, error) {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return false, fmt.Errorf("marshal %s: %w", filepath.Base(path), err)
	}
	raw = append(raw, '\n')
	return createExclusiveFile(path, raw, perm, isPrivate)
}

func createExclusiveFile(path string, data []byte, perm os.FileMode, isPrivate bool) (bool, error) {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, privateDirPerm); err != nil {
		return false, fmt.Errorf("create directory %s: %w", dir, err)
	}
	if isPrivate {
		if err := validateExistingPrivateTarget(cleanPath); err != nil {
			return false, err
		}
	}

	tmpPath, err := writeSyncedTempFile(dir, filepath.Base(cleanPath), data, perm)
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	// Hard-linking a fully written temp file onto cleanPath is atomic and never overwrites
	// an existing file (returns os.ErrExist when another creator won the race).
	if err := os.Link(tmpPath, cleanPath); err == nil {
		if isPrivate {
			if err := verifyPrivateFilePerm(cleanPath); err != nil {
				return false, err
			}
		}
		return true, nil
	} else if errors.Is(err, os.ErrExist) {
		return false, nil
	}

	// Fallback for filesystems that disallow hard links: exclusive create with O_CREATE|O_EXCL.
	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("exclusive create %s: %w", cleanPath, err)
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return false, fmt.Errorf("chmod %s: %w", cleanPath, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return false, fmt.Errorf("write %s: %w", cleanPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return false, fmt.Errorf("sync %s: %w", cleanPath, err)
	}
	if err := f.Close(); err != nil {
		return false, fmt.Errorf("close %s: %w", cleanPath, err)
	}
	if isPrivate {
		if err := verifyPrivateFilePerm(cleanPath); err != nil {
			return false, err
		}
	}
	return true, nil
}

func validateExistingPrivateTarget(cleanPath string) error {
	info, err := os.Lstat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", cleanPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s must not be a symlink", ErrInsecureCredentialFile, cleanPath)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: %s is a directory", ErrInsecureCredentialFile, cleanPath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s must be a regular file", ErrInsecureCredentialFile, cleanPath)
	}
	return nil
}

func writeSyncedTempFile(dir, baseName string, data []byte, perm os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(dir, "."+baseName+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	cleanup = false
	return tmpPath, nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode, isPrivate bool) (retErr error) {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, privateDirPerm); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}

	if isPrivate {
		if err := validateExistingPrivateTarget(cleanPath); err != nil {
			return err
		}
	}

	tmpPath, err := writeSyncedTempFile(dir, filepath.Base(cleanPath), data, perm)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := renameConfigFile(tmpPath, cleanPath); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, cleanPath, err)
	}
	renamed = true

	if isPrivate {
		if err := verifyPrivateFilePerm(cleanPath); err != nil {
			return err
		}
	}
	return nil
}

func readConfigFile(path string, isPrivate bool) ([]byte, error) {
	configFileIOMu.RLock()
	defer configFileIOMu.RUnlock()

	if isPrivate {
		if err := ensurePrivateFilePerm(path); err != nil {
			return nil, err
		}
	}
	// #nosec G304 -- path is the store's configured models.json or auth.json path.
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return raw, nil
}

func renameConfigFile(tmpPath, cleanPath string) error {
	configFileIOMu.Lock()
	defer configFileIOMu.Unlock()

	if runtime.GOOS != "windows" {
		return os.Rename(tmpPath, cleanPath)
	}
	// On Windows, a brief cross-process read handle (e.g. concurrent `eri ls`) can transiently
	// fail MoveFileExW with access denied / sharing violation; retry with short bounded backoff.
	backoff := time.Millisecond
	var err error
	for attempt := range 6 {
		err = os.Rename(tmpPath, cleanPath)
		if err == nil {
			return nil
		}
		if attempt == 5 || !isWindowsTransientRenameErr(err) {
			return err
		}
		time.Sleep(backoff)
		backoff *= 2
	}
	return err
}

func isWindowsTransientRenameErr(err error) bool {
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "access is denied") ||
		strings.Contains(msg, "being used by another process")
}

func ensurePrivateFilePerm(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s must not be a symlink", ErrInsecureCredentialFile, path)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: %s is a directory", ErrInsecureCredentialFile, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s must be a regular file", ErrInsecureCredentialFile, path)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if info.Mode().Perm() != privateFilePerm {
		if err := os.Chmod(path, privateFilePerm); err != nil {
			return fmt.Errorf("%w: chmod 0600 %s: %w", ErrInsecureCredentialFile, path, err)
		}
		return verifyPrivateFilePerm(path)
	}
	return nil
}

func verifyPrivateFilePerm(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: stat %s: %w", ErrInsecureCredentialFile, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s must not be a symlink", ErrInsecureCredentialFile, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s must be a regular file", ErrInsecureCredentialFile, path)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if got := info.Mode().Perm(); got != privateFilePerm {
		return fmt.Errorf("%w: %s has mode %04o, want %04o", ErrInsecureCredentialFile, path, got, privateFilePerm)
	}
	return nil
}

func unmarshalJSONObject(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON document")
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("expected JSON object, got %q", trimmed[0])
	}
	return json.Unmarshal(trimmed, dst)
}

func expandEnvPlaceholders(raw string, lookup func(string) (string, bool)) (string, []string, error) {
	return scanEnvPlaceholders(raw, true, lookup)
}

func extractEnvPlaceholders(raw string) ([]string, error) {
	_, vars, err := scanEnvPlaceholders(raw, false, nil)
	return vars, err
}

func scanEnvPlaceholders(raw string, resolve bool, lookup func(string) (string, bool)) (string, []string, error) {
	if !strings.Contains(raw, "${") {
		return raw, nil, nil
	}
	if resolve && lookup == nil {
		lookup = os.LookupEnv
	}

	var b strings.Builder
	if resolve {
		b.Grow(len(raw))
	}
	var vars []string
	i := 0
	for i < len(raw) {
		idx := strings.Index(raw[i:], "${")
		if idx < 0 {
			if resolve {
				b.WriteString(raw[i:])
			}
			break
		}
		if resolve {
			b.WriteString(raw[i : i+idx])
		}
		start := i + idx + 2
		endRel := strings.IndexByte(raw[start:], '}')
		if endRel < 0 {
			return "", nil, fmt.Errorf("%w: unclosed placeholder in credential", ErrInvalidEnvPlaceholder)
		}
		name := raw[start : start+endRel]
		if !isValidEnvVarName(name) {
			return "", nil, fmt.Errorf("%w: %q", ErrInvalidEnvPlaceholder, name)
		}
		vars = append(vars, name)
		if resolve {
			val, ok := lookup(name)
			if !ok || val == "" {
				return "", vars, fmt.Errorf("%w: %s", ErrMissingEnvVar, name)
			}
			b.WriteString(val)
		}
		i = start + endRel + 1
	}
	if !resolve {
		return "", vars, nil
	}
	return b.String(), vars, nil
}

func isValidEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
			continue
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}
