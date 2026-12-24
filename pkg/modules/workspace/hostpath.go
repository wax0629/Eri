package workspace

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// FileTargetPrefix is the canonical ResolvedTarget prefix for absolute or "~"-prefixed local file
// paths addressed by tools (#148), aligned with pkg/tools ("file:<abs-path>" / "file:~/<rel>").
const FileTargetPrefix = "file:"

// fileTarget is an opened root plus a slash-separated path inside it, together with the path shown
// to the model and the canonical ResolvedTarget.
type fileTarget struct {
	h              *rootHandle
	rel            string
	display        string
	resolvedTarget string
}

func (t fileTarget) close() { t.h.close() }

// workspaceTarget confines relPath to the effective workspace root of sessionID/projectID.
func (m *Manager) workspaceTarget(ctx context.Context, sessionID, projectID, rawPath string) (fileTarget, error) {
	relPath, err := NormalizeRelPath(rawPath)
	if err != nil {
		return fileTarget{}, err
	}
	h, err := m.openRoot(ctx, sessionID, projectID)
	if err != nil {
		return fileTarget{}, err
	}
	return fileTarget{h: h, rel: relPath, display: relPath, resolvedTarget: FormatResolvedTarget(relPath)}, nil
}

// hostTarget resolves raw using tool path semantics (#148, aligned with pi):
//   - "~" or "~/..." expands to the user home directory;
//   - absolute paths are used as-is (cleaned);
//   - relative paths (including "..") resolve against the session working directory
//     (dedicated directory > project directory > scratch directory). Only relative paths depend on
//     the working directory, so a missing dedicated directory never redirects them elsewhere
//     (#5 §3.2 #3 narrowed) while absolute paths keep working.
//
// No workspace fence is applied. The resolved path is canonicalized (existing prefix symlinks
// evaluated) and opened beneath the filesystem root so the shared hop-by-hop resolver, path locks,
// atomic writes, and version checks are reused unchanged.
func (m *Manager) hostTarget(ctx context.Context, sessionID, projectID, raw string) (fileTarget, error) {
	if err := m.requireReady(); err != nil {
		return fileTarget{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return fileTarget{}, err
	}
	if raw == "" {
		return fileTarget{}, fmt.Errorf("%w: file path is required", ErrInvalidInput)
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fileTarget{}, fmt.Errorf("%w: path contains forbidden control characters", ErrInvalidInput)
	}

	var abs, display, resolved string
	switch {
	case isHomeRelative(raw):
		home, err := m.homeDir()
		if err != nil {
			return fileTarget{}, err
		}
		rest := strings.ReplaceAll(raw[1:], `\`, "/")
		trimmedRest := strings.TrimLeft(rest, "/")
		if trimmedRest == "" {
			abs = home
			display = "~"
		} else {
			cleaned := path.Clean(trimmedRest)
			if cleaned == "." || cleaned == "" {
				abs = home
				display = "~"
			} else {
				abs = filepath.Join(home, filepath.FromSlash(cleaned))
				display = "~/" + cleaned
			}
		}
		resolved = FileTargetPrefix + display
	default:
		isAbs := filepath.IsAbs(raw)
		if err := validateHostPlatformPath(raw, filepath.Separator, isAbs); err != nil {
			return fileTarget{}, err
		}
		if isAbs {
			abs = filepath.Clean(raw)
			display = abs
			resolved = FileTargetPrefix + filepath.ToSlash(abs)
		} else {
			cwd, err := m.resolveTargetWorkspace(c, sessionID, projectID)
			if err != nil {
				return fileTarget{}, err
			}
			abs = filepath.Join(cwd.RootPath, filepath.FromSlash(raw))
			display = path.Clean(filepath.ToSlash(raw))
			resolved = TargetPrefix + display
		}
	}

	canon := canonicalizeHostPath(abs)
	vol := filepath.VolumeName(canon)
	rootDir := vol + string(filepath.Separator)
	rel := strings.TrimLeft(strings.TrimPrefix(canon, vol), `/\`)
	rel = filepath.ToSlash(rel)
	if rel == "" {
		rel = "."
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fileTarget{}, fmt.Errorf("open filesystem root %s: %w", rootDir, err)
	}
	return fileTarget{
		h:              &rootHandle{resolved: ResolvedWorkspace{RootPath: rootDir}, root: root, realRoot: rootDir},
		rel:            rel,
		display:        display,
		resolvedTarget: resolved,
	}, nil
}

func isHomeRelative(raw string) bool {
	return raw == "~" || strings.HasPrefix(raw, "~/") || (filepath.Separator == '\\' && strings.HasPrefix(raw, `~\`))
}

// validateHostPlatformPath prevents cross-OS absolute/rooted path forms (classified as file:<...>
// by pkg/tools) from silently falling back to the session working directory when filepath.IsAbs is
// false on the current host OS.
func validateHostPlatformPath(raw string, sep byte, isAbs bool) error {
	if isAbs {
		return nil
	}
	if hasWindowsDrivePrefix(raw) {
		if sep == '\\' {
			return fmt.Errorf("%w: drive-relative path %q requires an explicit separator (e.g. C:\\dir\\file)", ErrInvalidInput, raw)
		}
		return fmt.Errorf("%w: Windows drive path %q is not valid on this host OS", ErrInvalidInput, raw)
	}
	if strings.HasPrefix(raw, "/") || (sep == '\\' && strings.HasPrefix(raw, `\`)) {
		return fmt.Errorf("%w: rooted path %q without a drive letter is not valid on Windows; use an explicit drive path such as C:\\dir\\file", ErrInvalidInput, raw)
	}
	return nil
}

func (m *Manager) homeDir() (string, error) {
	if m.userHomeDir != "" {
		return m.userHomeDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: cannot resolve user home directory for \"~\" path: %w", ErrInvalidInput, err)
	}
	if home == "" || !utf8.ValidString(home) || strings.ContainsAny(home, "\x00\r\n") {
		return "", fmt.Errorf("%w: user home directory is invalid for \"~\" path", ErrInvalidInput)
	}
	cleaned := filepath.Clean(home)
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: user home directory must be an absolute path", ErrInvalidInput)
	}
	return cleaned, nil
}

// canonicalizeHostPath evaluates symlinks along the longest existing prefix of abs and appends the
// remaining (not yet existing) components, so callers operate on a symlink-free canonical path.
func canonicalizeHostPath(abs string) string {
	cur := abs
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// isFilesystemRoot reports whether p is a filesystem (volume) root such as "/" or `C:\`.
func isFilesystemRoot(p string) bool {
	return p != "" && filepath.Dir(p) == p
}
