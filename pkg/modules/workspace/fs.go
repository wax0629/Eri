package workspace

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultDirPerm    os.FileMode = 0o750
	defaultFilePerm   os.FileMode = 0o600
	binarySniffBytes              = 8192
	tempFilePattern               = ".eri-tmp-*"
	maxRelockAttempts             = 3
)

// ListDirRequest configures a sandboxed directory listing inside a trusted workspace.
type ListDirRequest struct {
	SessionID             string
	ProjectID             string
	Path                  string   // Relative directory path; "" or "." lists workspace root.
	Recursive             bool     // When true, recursively traverses subdirectories (never following symlinked dirs).
	MaxDepth              int      // Optional maximum recursion depth when Recursive is true (<= 0 means unlimited).
	MaxEntries            int      // Optional entry cap (<= 0 defaults to DefaultListDirLimit).
	IgnoredNames          []string // Additional entry names to ignore alongside Manager defaults (e.g. ".git").
	DisableDefaultIgnores bool     // When true, ignores Manager default ignored names (only IgnoredNames apply).
}

// DirEntry describes one file or directory inside a trusted workspace.
type DirEntry struct {
	Name           string    `json:"name"`
	RelPath        string    `json:"rel_path"`
	ResolvedTarget string    `json:"resolved_target"`
	IsDir          bool      `json:"is_dir"`
	IsSymlink      bool      `json:"is_symlink,omitempty"`
	SizeBytes      int64     `json:"size_bytes"`
	ModTime        time.Time `json:"mod_time"`
}

// ListDirResult holds the stably sorted directory listing and truncation flag.
type ListDirResult struct {
	RootPath       string     `json:"root_path"`
	RelPath        string     `json:"rel_path"`
	ResolvedTarget string     `json:"resolved_target"`
	Entries        []DirEntry `json:"entries"`
	Truncated      bool       `json:"truncated"`
}

// ReadFileRequest configures a sandboxed line-ranged file read inside a trusted workspace.
type ReadFileRequest struct {
	SessionID string
	ProjectID string
	Path      string
	Offset    int // 1-based start line (<= 0 defaults to 1).
	Limit     int // Maximum lines to return (<= 0 defaults to Manager's defaultReadLimit).
	MaxBytes  int // Maximum content bytes to return (<= 0 defaults to Manager's defaultReadBytes).
}

// ReadFileResult returns the requested file slice, full-file version fingerprint, and metadata.
type ReadFileResult struct {
	RelPath        string `json:"rel_path"`
	ResolvedTarget string `json:"resolved_target"`
	Content        string `json:"content"`
	Version        string `json:"version"`
	TotalLines     int    `json:"total_lines"`
	StartLine      int    `json:"start_line"`
	EndLine        int    `json:"end_line"`
	SizeBytes      int64  `json:"size_bytes"`
	IsBinary       bool   `json:"is_binary"`
	Truncated      bool   `json:"truncated"`
}

// WriteFileRequest configures a sandboxed atomic file create or overwrite inside a trusted workspace.
type WriteFileRequest struct {
	SessionID       string
	ProjectID       string
	Path            string
	Content         string
	ExpectedVersion string // Optional optimistic concurrency guard; must match current disk Version when non-empty.
	CreateOnly      bool   // When true, fails with ErrVersionConflict if the file already exists.
}

// WriteFileResult returns the canonical path, version transition, and unified diff summary for WriteFile.
type WriteFileResult struct {
	RelPath         string      `json:"rel_path"`
	ResolvedTarget  string      `json:"resolved_target"`
	Created         bool        `json:"created"`
	PreviousVersion string      `json:"previous_version,omitempty"`
	Version         string      `json:"version"`
	BytesWritten    int         `json:"bytes_written"`
	Diff            DiffSummary `json:"diff"`
}

// EditFileRequest configures a sandboxed exact-match text edit with optimistic version locking.
type EditFileRequest struct {
	SessionID       string
	ProjectID       string
	Path            string
	OldText         string
	NewText         string
	ExpectedVersion string // Optional optimistic concurrency guard; verified inside the path lock.
	ReplaceAll      bool   // When false, requires OldText to match exactly once.
}

// EditFileResult returns the updated version, replacement count, and unified diff summary for EditFile.
type EditFileResult struct {
	RelPath         string      `json:"rel_path"`
	ResolvedTarget  string      `json:"resolved_target"`
	PreviousVersion string      `json:"previous_version"`
	Version         string      `json:"version"`
	Replacements    int         `json:"replacements"`
	Diff            DiffSummary `json:"diff"`
}

// NormalizeRelPath validates and canonicalizes a workspace-relative file path using forward slashes.
// Traversal segments (".."), absolute paths, and root paths ("" or ".") are rejected.
func NormalizeRelPath(raw string) (string, error) {
	return normalizeRelPath(raw, false)
}

func normalizeRelPath(raw string, allowRoot bool) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: path contains forbidden control characters", ErrInvalidInput)
	}
	if raw == "" {
		if allowRoot {
			return ".", nil
		}
		return "", fmt.Errorf("%w: file path is required", ErrInvalidInput)
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") || hasWindowsDrivePrefix(raw) {
		return "", fmt.Errorf("%w: absolute path %q is not allowed", ErrPathEscape, raw)
	}

	slashed := strings.ReplaceAll(raw, "\\", "/")
	parts := strings.Split(slashed, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", fmt.Errorf("%w: parent traversal %q is not allowed", ErrPathEscape, raw)
		}
		cleanParts = append(cleanParts, seg)
	}
	if len(cleanParts) == 0 {
		if allowRoot {
			return ".", nil
		}
		return "", fmt.Errorf("%w: path %q refers to workspace root directory", ErrIsDirectory, raw)
	}
	return path.Join(cleanParts...), nil
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

type rootHandle struct {
	resolved ResolvedWorkspace
	root     *os.Root
	realRoot string
}

func (h *rootHandle) close() {
	if h != nil && h.root != nil {
		_ = h.root.Close()
	}
}

func (m *Manager) openRoot(ctx context.Context, sessionID, projectID string) (*rootHandle, error) {
	if err := m.requireReady(); err != nil {
		return nil, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return nil, err
	}
	resolved, err := m.resolveTargetWorkspace(c, sessionID, projectID)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(resolved.RootPath)
	if err != nil {
		if resolved.Dedicated {
			return nil, fmt.Errorf("%w: open dedicated root %s: %w", ErrDedicatedWorkspaceMissing, resolved.RootPath, err)
		}
		return nil, fmt.Errorf("%w: open root %s: %w", ErrWorkspaceMissing, resolved.RootPath, err)
	}
	realRoot, err := filepath.EvalSymlinks(resolved.RootPath)
	if err != nil {
		_ = root.Close()
		if resolved.Dedicated {
			return nil, fmt.Errorf("%w: resolve dedicated root %s: %w", ErrDedicatedWorkspaceMissing, resolved.RootPath, err)
		}
		return nil, fmt.Errorf("%w: resolve root %s: %w", ErrWorkspaceMissing, resolved.RootPath, err)
	}
	realRoot = filepath.Clean(realRoot)
	return &rootHandle{resolved: resolved, root: root, realRoot: realRoot}, nil
}

// ListDir lists entries in a trusted workspace directory with configurable ignores,
// deterministic ordering (directories first, then lexicographical path), and symlink escape filtering.
func (m *Manager) ListDir(ctx context.Context, req ListDirRequest) (ListDirResult, error) {
	if req.MaxEntries < 0 || req.MaxDepth < 0 {
		return ListDirResult{}, fmt.Errorf("%w: max_entries and max_depth must be >= 0", ErrInvalidInput)
	}
	relDir, err := normalizeRelPath(req.Path, true)
	if err != nil {
		return ListDirResult{}, err
	}
	h, err := m.openRoot(ctx, req.SessionID, req.ProjectID)
	if err != nil {
		return ListDirResult{}, err
	}
	defer h.close()

	if err := checkPathChainForEscape(h.root, h.realRoot, relDir); err != nil {
		return ListDirResult{}, err
	}
	dirInfo, err := statSafeInRoot(h.root, h.realRoot, relDir)
	if err != nil {
		return ListDirResult{}, classifyRootErr(h.root, h.realRoot, relDir, err)
	}
	if !dirInfo.IsDir() {
		return ListDirResult{}, fmt.Errorf("%w: %s", ErrNotDirectory, relDir)
	}

	ignored := m.effectiveIgnoredNames(req.IgnoredNames, req.DisableDefaultIgnores)
	maxEntries := req.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultListDirLimit
	}

	c := ctxOrBG(ctx)
	entries := make([]DirEntry, 0)
	truncated := false
	if err := walkWorkspaceDir(c, h.root, h.realRoot, relDir, 1, req.Recursive, req.MaxDepth, maxEntries, ignored, &entries, &truncated); err != nil {
		return ListDirResult{}, err
	}

	return ListDirResult{
		RootPath:       h.resolved.RootPath,
		RelPath:        relDir,
		ResolvedTarget: FormatResolvedTarget(relDir),
		Entries:        entries,
		Truncated:      truncated,
	}, nil
}

func walkWorkspaceDir(
	ctx context.Context,
	root *os.Root,
	realRoot string,
	relDir string,
	depth int,
	recursive bool,
	maxDepth int,
	maxEntries int,
	ignored map[string]struct{},
	out *[]DirEntry,
	truncated *bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	openDir := relDir
	if isSymlinkToRoot(root, realRoot, relDir) {
		openDir = "."
	}
	f, err := root.Open(openDir)
	if err != nil {
		return classifyRootErr(root, realRoot, relDir, err)
	}
	rawEntries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return fmt.Errorf("read directory %s: %w", relDir, readErr)
	}

	resolvedLevel := make([]DirEntry, 0, len(rawEntries))
	for _, de := range rawEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := de.Name()
		if _, skip := ignored[name]; skip {
			continue
		}
		entryRel := name
		if relDir != "." {
			entryRel = path.Join(relDir, name)
		}

		isSymlink := de.Type()&os.ModeSymlink != 0
		var info os.FileInfo
		if isSymlink {
			// Skip symlinks that escape the workspace root or are broken; never traverse out of root.
			if checkPathChainForEscape(root, realRoot, entryRel) != nil {
				continue
			}
			sinfo, serr := statSafeInRoot(root, realRoot, entryRel)
			if serr != nil {
				continue
			}
			info = sinfo
		} else {
			linfo, lerr := de.Info()
			if lerr != nil {
				continue
			}
			info = linfo
		}

		size := info.Size()
		if info.IsDir() {
			size = 0
		}
		resolvedLevel = append(resolvedLevel, DirEntry{
			Name:           name,
			RelPath:        entryRel,
			ResolvedTarget: FormatResolvedTarget(entryRel),
			IsDir:          info.IsDir(),
			IsSymlink:      isSymlink,
			SizeBytes:      size,
			ModTime:        info.ModTime().UTC(),
		})
	}

	// Deterministic strict weak ordering per directory: directories first, then lexicographical Name.
	slices.SortFunc(resolvedLevel, func(a, b DirEntry) int {
		if a.IsDir != b.IsDir {
			if a.IsDir {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})

	for _, entry := range resolvedLevel {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(*out) >= maxEntries {
			*truncated = true
			return nil
		}
		*out = append(*out, entry)

		// Recurse only into real subdirectories (never symlinked directories to prevent cycles/escapes).
		if recursive && entry.IsDir && !entry.IsSymlink && (maxDepth <= 0 || depth < maxDepth) {
			if err := walkWorkspaceDir(ctx, root, realRoot, entry.RelPath, depth+1, recursive, maxDepth, maxEntries, ignored, out, truncated); err != nil {
				return err
			}
			if *truncated {
				return nil
			}
		}
	}
	return nil
}

func (m *Manager) effectiveIgnoredNames(extra []string, disableDefaults bool) map[string]struct{} {
	ignored := make(map[string]struct{}, len(m.ignoredNames)+len(extra))
	if !disableDefaults {
		for k := range m.ignoredNames {
			ignored[k] = struct{}{}
		}
	}
	for _, n := range extra {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			ignored[trimmed] = struct{}{}
		}
	}
	return ignored
}

// ReadFile reads a line-ranged slice of a file inside a trusted workspace and returns
// its full-file SHA-256 version fingerprint for subsequent optimistic writes/edits.
func (m *Manager) ReadFile(ctx context.Context, req ReadFileRequest) (ReadFileResult, error) {
	if req.Offset < 0 || req.Limit < 0 || req.MaxBytes < 0 {
		return ReadFileResult{}, fmt.Errorf("%w: offset, limit, and max_bytes must be >= 0", ErrInvalidInput)
	}
	relPath, err := NormalizeRelPath(req.Path)
	if err != nil {
		return ReadFileResult{}, err
	}
	h, err := m.openRoot(ctx, req.SessionID, req.ProjectID)
	if err != nil {
		return ReadFileResult{}, err
	}
	defer h.close()

	if err := checkPathChainForEscape(h.root, h.realRoot, relPath); err != nil {
		return ReadFileResult{}, err
	}

	lockKey, err := resolveLockKey(h.realRoot, relPath)
	if err != nil {
		return ReadFileResult{}, err
	}
	unlock := m.lockRead(lockKey)
	defer unlock()

	data, info, err := readRegularFileBounded(h.root, h.realRoot, relPath, m.maxReadBytes)
	if err != nil {
		return ReadFileResult{}, err
	}

	version := ContentVersion(data)
	sizeBytes := info.Size()
	if isBinaryContent(data) {
		return ReadFileResult{
			RelPath:        relPath,
			ResolvedTarget: FormatResolvedTarget(relPath),
			Version:        version,
			SizeBytes:      sizeBytes,
			IsBinary:       true,
		}, nil
	}

	offset := req.Offset
	if offset <= 0 {
		offset = 1
	}
	limit := req.Limit
	if limit <= 0 {
		limit = m.defaultReadLimit
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = m.defaultReadBytes
	}

	content, totalLines, startLine, endLine, truncated := sliceTextLines(string(data), offset, limit, maxBytes)
	return ReadFileResult{
		RelPath:        relPath,
		ResolvedTarget: FormatResolvedTarget(relPath),
		Content:        content,
		Version:        version,
		TotalLines:     totalLines,
		StartLine:      startLine,
		EndLine:        endLine,
		SizeBytes:      sizeBytes,
		IsBinary:       false,
		Truncated:      truncated,
	}, nil
}

// WriteFile atomically creates or overwrites a file inside a trusted workspace under a path-level lock.
//
// Invariant #5 §3.2 #8: when CreateOnly is true on an existing file, or ExpectedVersion does not match
// the current on-disk version (including when a previously existing file was deleted), WriteFile returns
// ErrVersionConflict without modifying the file or creating parent directories.
func (m *Manager) WriteFile(ctx context.Context, req WriteFileRequest) (WriteFileResult, error) {
	relPath, err := NormalizeRelPath(req.Path)
	if err != nil {
		return WriteFileResult{}, err
	}
	if int64(len(req.Content)) > m.maxWriteBytes {
		return WriteFileResult{}, fmt.Errorf("%w: write content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, len(req.Content), m.maxWriteBytes)
	}
	h, err := m.openRoot(ctx, req.SessionID, req.ProjectID)
	if err != nil {
		return WriteFileResult{}, err
	}
	defer h.close()

	var result WriteFileResult
	err = m.withWriteLock(h.root, h.realRoot, relPath, func(realDest string) error {
		if err := validateExistingParents(h.root, h.realRoot, relPath); err != nil {
			return err
		}

		var (
			created     bool
			oldContent  string
			prevVersion string
			perm        = defaultFilePerm
		)

		linfo, lerr := h.root.Lstat(relPath)
		switch {
		case lerr == nil:
			if linfo.Mode()&os.ModeSymlink != 0 {
				if err := validateWriteSymlinkTarget(h.root, h.realRoot, relPath); err != nil {
					return err
				}
			} else {
				if linfo.IsDir() {
					return fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
				}
				if !linfo.Mode().IsRegular() {
					return fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, relPath)
				}
			}
			if req.CreateOnly {
				return fmt.Errorf("%w: file %q already exists", ErrVersionConflict, relPath)
			}
			oldBytes, statInfo, err := readRegularFileBounded(h.root, h.realRoot, relPath, m.maxReadBytes)
			if err != nil {
				return err
			}
			currentVersion := ContentVersion(oldBytes)
			if req.ExpectedVersion != "" && req.ExpectedVersion != currentVersion {
				return fmt.Errorf("%w: file %q version mismatch (expected %s, current %s)", ErrVersionConflict, relPath, req.ExpectedVersion, currentVersion)
			}
			created = false
			oldContent = string(oldBytes)
			prevVersion = currentVersion
			if modePerm := statInfo.Mode().Perm(); modePerm != 0 {
				perm = modePerm
			}

		case errors.Is(lerr, os.ErrNotExist):
			if req.ExpectedVersion != "" {
				return fmt.Errorf("%w: file %q does not exist (expected %s)", ErrVersionConflict, relPath, req.ExpectedVersion)
			}
			parentRel := path.Dir(relPath)
			if err := mkdirAllInRoot(h.root, h.realRoot, parentRel); err != nil {
				return err
			}
			// Recompute realDest after creating parent directories to guarantee realParent is strictly inside realRoot.
			var err error
			realDest, err = resolveRealWriteDest(h.root, h.realRoot, relPath)
			if err != nil {
				return err
			}
			created = true

		default:
			return classifyRootErr(h.root, h.realRoot, relPath, lerr)
		}

		newBytes := []byte(req.Content)
		if err := atomicWriteSynced(realDest, newBytes, perm); err != nil {
			return err
		}

		newVersion := ContentVersion(newBytes)
		diff := BuildUnifiedDiff(relPath, oldContent, req.Content, created)
		result = WriteFileResult{
			RelPath:         relPath,
			ResolvedTarget:  FormatResolvedTarget(relPath),
			Created:         created,
			PreviousVersion: prevVersion,
			Version:         newVersion,
			BytesWritten:    len(newBytes),
			Diff:            diff,
		}
		return nil
	})
	if err != nil {
		return WriteFileResult{}, err
	}
	return result, nil
}

// EditFile performs an optimistic-locked exact text replacement on an existing text file,
// writing the updated content atomically and returning a standard unified diff + stable EditDiffRef.
func (m *Manager) EditFile(ctx context.Context, req EditFileRequest) (EditFileResult, error) {
	if req.OldText == "" {
		return EditFileResult{}, fmt.Errorf("%w: old_text is required", ErrInvalidInput)
	}
	if req.OldText == req.NewText {
		return EditFileResult{}, fmt.Errorf("%w: old_text and new_text are identical", ErrInvalidInput)
	}
	relPath, err := NormalizeRelPath(req.Path)
	if err != nil {
		return EditFileResult{}, err
	}
	h, err := m.openRoot(ctx, req.SessionID, req.ProjectID)
	if err != nil {
		return EditFileResult{}, err
	}
	defer h.close()

	var result EditFileResult
	err = m.withWriteLock(h.root, h.realRoot, relPath, func(realDest string) error {
		linfo, lerr := h.root.Lstat(relPath)
		if lerr != nil {
			return classifyRootErr(h.root, h.realRoot, relPath, lerr)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			if err := validateWriteSymlinkTarget(h.root, h.realRoot, relPath); err != nil {
				return err
			}
		} else if linfo.IsDir() {
			return fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
		}

		oldBytes, statInfo, err := readRegularFileBounded(h.root, h.realRoot, relPath, m.maxReadBytes)
		if err != nil {
			return err
		}
		if isBinaryContent(oldBytes) {
			return fmt.Errorf("%w: %s", ErrBinaryFile, relPath)
		}

		currentVersion := ContentVersion(oldBytes)
		if req.ExpectedVersion != "" && req.ExpectedVersion != currentVersion {
			return fmt.Errorf("%w: file %q version mismatch (expected %s, current %s)", ErrVersionConflict, relPath, req.ExpectedVersion, currentVersion)
		}

		oldContent := string(oldBytes)
		matchCount := strings.Count(oldContent, req.OldText)
		if matchCount == 0 {
			return fmt.Errorf("%w: %s", ErrEditTargetNotFound, relPath)
		}
		if matchCount > 1 && !req.ReplaceAll {
			return fmt.Errorf("%w: %s (%d matches)", ErrEditTargetAmbiguous, relPath, matchCount)
		}

		var (
			newContent   string
			replacements int
		)
		if req.ReplaceAll {
			newContent = strings.ReplaceAll(oldContent, req.OldText, req.NewText)
			replacements = matchCount
		} else {
			newContent = strings.Replace(oldContent, req.OldText, req.NewText, 1)
			replacements = 1
		}
		if int64(len(newContent)) > m.maxWriteBytes {
			return fmt.Errorf("%w: edited content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, len(newContent), m.maxWriteBytes)
		}

		perm := defaultFilePerm
		if modePerm := statInfo.Mode().Perm(); modePerm != 0 {
			perm = modePerm
		}
		newBytes := []byte(newContent)
		if err := atomicWriteSynced(realDest, newBytes, perm); err != nil {
			return err
		}

		newVersion := ContentVersion(newBytes)
		diff := BuildUnifiedDiff(relPath, oldContent, newContent, false)
		result = EditFileResult{
			RelPath:         relPath,
			ResolvedTarget:  FormatResolvedTarget(relPath),
			PreviousVersion: currentVersion,
			Version:         newVersion,
			Replacements:    replacements,
			Diff:            diff,
		}
		return nil
	})
	if err != nil {
		return EditFileResult{}, err
	}
	return result, nil
}

// withWriteLock acquires the canonical path write lock, re-validating symlink resolution
// inside the lock so concurrent operations through symlinks serialize on the same target.
func (m *Manager) withWriteLock(root *os.Root, realRoot, relPath string, fn func(realDest string) error) error {
	for attempt := 0; attempt < maxRelockAttempts; attempt++ {
		if err := checkPathChainForEscape(root, realRoot, relPath); err != nil {
			return err
		}
		key, err := resolveLockKey(realRoot, relPath)
		if err != nil {
			return err
		}
		unlock := m.lockWrite(key)

		if err := checkPathChainForEscape(root, realRoot, relPath); err != nil {
			unlock()
			return err
		}
		actualKey, err := resolveLockKey(realRoot, relPath)
		if err != nil {
			unlock()
			return err
		}
		if actualKey != key {
			unlock()
			continue
		}

		err = fn(actualKey)
		unlock()
		return err
	}
	return fmt.Errorf("%w: target path %q changed concurrently while acquiring lock", ErrVersionConflict, relPath)
}

func (m *Manager) lockRead(key string) func() {
	entry := m.acquirePathEntry(key)
	entry.mu.RLock()
	return func() {
		entry.mu.RUnlock()
		m.releasePathEntry(key, entry)
	}
}

func (m *Manager) lockWrite(key string) func() {
	entry := m.acquirePathEntry(key)
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		m.releasePathEntry(key, entry)
	}
}

func (m *Manager) acquirePathEntry(key string) *pathLockEntry {
	m.locksMu.Lock()
	defer m.locksMu.Unlock()
	if m.pathLocks == nil {
		m.pathLocks = make(map[string]*pathLockEntry)
	}
	entry, ok := m.pathLocks[key]
	if !ok {
		entry = &pathLockEntry{}
		m.pathLocks[key] = entry
	}
	entry.refs++
	return entry
}

func (m *Manager) releasePathEntry(key string, entry *pathLockEntry) {
	m.locksMu.Lock()
	defer m.locksMu.Unlock()
	entry.refs--
	if entry.refs == 0 && m.pathLocks[key] == entry {
		delete(m.pathLocks, key)
	}
}

func resolveLockKey(realRoot, relPath string) (string, error) {
	candidate := filepath.Join(realRoot, filepath.FromSlash(relPath))
	if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
		resolved = filepath.Clean(resolved)
		if err := checkWithinRealRoot(realRoot, resolved); err != nil {
			return "", err
		}
		return resolved, nil
	}

	// Target does not exist yet: resolve the deepest existing ancestor inside realRoot
	// and join the remaining non-existent suffix.
	parts := strings.Split(relPath, "/")
	existing := realRoot
	idx := 0
	for ; idx < len(parts); idx++ {
		next := filepath.Join(existing, parts[idx])
		resolved, err := filepath.EvalSymlinks(next)
		if err != nil {
			break
		}
		resolved = filepath.Clean(resolved)
		if err := checkWithinRealRoot(realRoot, resolved); err != nil {
			return "", err
		}
		existing = resolved
	}
	full := existing
	for ; idx < len(parts); idx++ {
		full = filepath.Join(full, parts[idx])
	}
	full = filepath.Clean(full)
	if err := checkWithinRealRoot(realRoot, full); err != nil {
		return "", err
	}
	return full, nil
}

func resolveRealWriteDest(root *os.Root, realRoot, relPath string) (string, error) {
	if err := checkPathChainForEscape(root, realRoot, relPath); err != nil {
		return "", err
	}
	parentRel := path.Dir(relPath)
	baseName := path.Base(relPath)
	parentOS := realRoot
	if parentRel != "." {
		parentOS = filepath.Join(realRoot, filepath.FromSlash(parentRel))
	}
	realParent, err := filepath.EvalSymlinks(parentOS)
	if err != nil {
		return "", fmt.Errorf("resolve parent directory %s: %w", parentRel, err)
	}
	realParent = filepath.Clean(realParent)
	if err := checkWithinRealRoot(realRoot, realParent); err != nil {
		return "", err
	}
	dest := filepath.Join(realParent, baseName)
	if err := checkWithinRealRoot(realRoot, dest); err != nil {
		return "", err
	}
	return dest, nil
}

func validateExistingParents(root *os.Root, realRoot, relPath string) error {
	parentRel := path.Dir(relPath)
	if parentRel == "." || parentRel == "" {
		return nil
	}
	parts := strings.Split(parentRel, "/")
	cur := ""
	for _, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur = path.Join(cur, seg)
		}
		linfo, lerr := root.Lstat(cur)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				return nil
			}
			return classifyRootErr(root, realRoot, cur, lerr)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			if err := checkSymlinkWithinRoot(root, realRoot, cur); err != nil {
				return err
			}
			sinfo, serr := statSafeInRoot(root, realRoot, cur)
			if serr != nil {
				return classifyRootErr(root, realRoot, cur, serr)
			}
			if !sinfo.IsDir() {
				return fmt.Errorf("%w: parent %s is not a directory", ErrNotDirectory, cur)
			}
			continue
		}
		if !linfo.IsDir() {
			return fmt.Errorf("%w: parent %s is not a directory", ErrNotDirectory, cur)
		}
	}
	return nil
}

func mkdirAllInRoot(root *os.Root, realRoot, parentRel string) error {
	if parentRel == "." || parentRel == "" {
		return nil
	}
	parts := strings.Split(parentRel, "/")
	cur := ""
	for _, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur = path.Join(cur, seg)
		}
		linfo, lerr := root.Lstat(cur)
		if lerr == nil {
			if linfo.Mode()&os.ModeSymlink != 0 {
				if err := checkSymlinkWithinRoot(root, realRoot, cur); err != nil {
					return err
				}
				sinfo, serr := statSafeInRoot(root, realRoot, cur)
				if serr != nil {
					return classifyRootErr(root, realRoot, cur, serr)
				}
				if !sinfo.IsDir() {
					return fmt.Errorf("%w: parent %s is not a directory", ErrNotDirectory, cur)
				}
				continue
			}
			if !linfo.IsDir() {
				return fmt.Errorf("%w: parent %s is not a directory", ErrNotDirectory, cur)
			}
			continue
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return classifyRootErr(root, realRoot, cur, lerr)
		}
		if err := root.Mkdir(cur, defaultDirPerm); err != nil && !errors.Is(err, os.ErrExist) {
			return classifyRootErr(root, realRoot, cur, err)
		}
	}
	return nil
}

func validateWriteSymlinkTarget(root *os.Root, realRoot, relPath string) error {
	if err := checkSymlinkWithinRoot(root, realRoot, relPath); err != nil {
		return err
	}
	sinfo, serr := statSafeInRoot(root, realRoot, relPath)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("%w: dangling symlink %s", ErrFileNotFound, relPath)
		}
		return classifyRootErr(root, realRoot, relPath, serr)
	}
	if sinfo.IsDir() {
		return fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
	}
	if !sinfo.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, relPath)
	}
	return nil
}

func checkPathChainForEscape(root *os.Root, realRoot, relPath string) error {
	if relPath == "." || relPath == "" {
		return nil
	}
	parts := strings.Split(relPath, "/")
	cur := ""
	for _, seg := range parts {
		if cur == "" {
			cur = seg
		} else {
			cur = path.Join(cur, seg)
		}
		linfo, lerr := root.Lstat(cur)
		if lerr != nil {
			if isEscapeErr(lerr) {
				return fmt.Errorf("%w: %s: %w", ErrPathEscape, relPath, lerr)
			}
			if errors.Is(lerr, os.ErrNotExist) {
				return nil
			}
			return nil
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			if err := checkSymlinkWithinRoot(root, realRoot, cur); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkSymlinkWithinRoot(root *os.Root, realRoot, relPath string) error {
	parentRel := path.Dir(relPath)
	baseName := path.Base(relPath)
	parentOS := realRoot
	if parentRel != "." {
		parentOS = filepath.Join(realRoot, filepath.FromSlash(parentRel))
	}
	realParent, err := filepath.EvalSymlinks(parentOS)
	if err != nil {
		return fmt.Errorf("%w: symlink %q parent cannot be verified", ErrPathEscape, relPath)
	}
	realParent = filepath.Clean(realParent)
	if err := checkWithinRealRoot(realRoot, realParent); err != nil {
		return err
	}

	linkOS := filepath.Join(realParent, baseName)
	linkTarget, err := os.Readlink(linkOS)
	if err != nil {
		return fmt.Errorf("%w: symlink %q cannot be inspected", ErrPathEscape, relPath)
	}
	if filepath.IsAbs(linkTarget) || strings.HasPrefix(linkTarget, "/") || strings.HasPrefix(linkTarget, "\\") || hasWindowsDrivePrefix(linkTarget) {
		return fmt.Errorf("%w: absolute symlink %q is forbidden", ErrPathEscape, relPath)
	}
	joined := filepath.Clean(filepath.Join(realParent, linkTarget))
	if err := checkWithinRealRoot(realRoot, joined); err != nil {
		return fmt.Errorf("%w: symlink %q targets outside workspace", ErrPathEscape, relPath)
	}

	resolved, evalErr := filepath.EvalSymlinks(linkOS)
	if evalErr == nil {
		resolved = filepath.Clean(resolved)
		if err := checkWithinRealRoot(realRoot, resolved); err != nil {
			return fmt.Errorf("%w: symlink %q resolves outside workspace", ErrPathEscape, relPath)
		}
		// Guard against Go 1.24.0 os.Root.Stat panic when a symlink resolves directly to the root directory itself.
		if resolved == realRoot {
			return nil
		}
		if _, serr := root.Stat(relPath); serr != nil && isEscapeErr(serr) {
			return fmt.Errorf("%w: symlink %q escapes workspace root", ErrPathEscape, relPath)
		}
		return nil
	}

	// Dangling or chained symlink: verify with os.Root unless it points directly to root itself.
	if joined == realRoot {
		return nil
	}
	if _, serr := root.Stat(relPath); serr != nil && isEscapeErr(serr) {
		return fmt.Errorf("%w: symlink %q escapes workspace root", ErrPathEscape, relPath)
	}
	return nil
}

// isSymlinkToRoot reports whether relPath is a symlink that resolves directly to realRoot.
// Avoiding os.Root.Stat/Open directly on such paths prevents hitting Go 1.24.0's os/root_openat.go
// index-out-of-range panic when symlink resolution yields an empty relative component slice.
func isSymlinkToRoot(root *os.Root, realRoot, relPath string) bool {
	if relPath == "." || relPath == "" {
		return false
	}
	linfo, err := root.Lstat(relPath)
	if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		return false
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(realRoot, filepath.FromSlash(relPath)))
	if err != nil {
		return false
	}
	return filepath.Clean(resolved) == realRoot
}

func statSafeInRoot(root *os.Root, realRoot, relPath string) (os.FileInfo, error) {
	if isSymlinkToRoot(root, realRoot, relPath) {
		return root.Stat(".")
	}
	return root.Stat(relPath)
}

func checkWithinRealRoot(realRoot, candidate string) error {
	rel, err := filepath.Rel(realRoot, candidate)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPathEscape, err)
	}
	if rel == "." {
		return nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: resolved path escapes workspace root", ErrPathEscape)
	}
	return nil
}

func classifyRootErr(root *os.Root, realRoot, relPath string, err error) error {
	if err == nil {
		return nil
	}
	if isEscapeErr(err) {
		return fmt.Errorf("%w: %s: %w", ErrPathEscape, relPath, err)
	}
	if escErr := checkPathChainForEscape(root, realRoot, relPath); escErr != nil {
		return escErr
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrFileNotFound, relPath)
	}
	return err
}

func isEscapeErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "escapes from")
}

func readRegularFileBounded(root *os.Root, realRoot, relPath string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if isSymlinkToRoot(root, realRoot, relPath) {
		return nil, nil, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
	}
	f, err := root.Open(relPath)
	if err != nil {
		return nil, nil, classifyRootErr(root, realRoot, relPath, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", relPath, err)
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, relPath)
	}
	if info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s (%d bytes) exceeds read limit (%d bytes)", ErrFileTooLarge, relPath, info.Size(), maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", relPath, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds read limit (%d bytes)", ErrFileTooLarge, relPath, maxBytes)
	}
	return data, info, nil
}

func atomicWriteSynced(destPath string, data []byte, perm os.FileMode) (retErr error) {
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, tempFilePattern)
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = os.Remove(tmpPath)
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

	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("atomic replace %s: %w", filepath.Base(destPath), err)
	}
	renamed = true
	return nil
}

func isBinaryContent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	sample := data
	truncated := false
	if len(sample) > binarySniffBytes {
		sample = sample[:binarySniffBytes]
		truncated = true
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	if truncated {
		// Trim up to 3 trailing bytes if the sample boundary split a multi-byte UTF-8 rune.
		for trim := 0; trim < 3 && len(sample) > 0 && !utf8.Valid(sample); trim++ {
			sample = sample[:len(sample)-1]
		}
	}
	return !utf8.Valid(sample)
}

func sliceTextLines(text string, offset, limit, maxBytes int) (content string, totalLines, startLine, endLine int, truncated bool) {
	if text == "" {
		return "", 0, 0, 0, false
	}
	lines := splitLinesPreserveEnding(text)
	totalLines = len(lines)
	if offset > totalLines {
		return "", totalLines, offset, 0, false
	}

	startIdx := offset - 1
	endIdx := min(startIdx+limit, totalLines)
	if endIdx < totalLines {
		truncated = true
	}

	var b strings.Builder
	actualEnd := startIdx
	for i := startIdx; i < endIdx; i++ {
		line := lines[i]
		if b.Len()+len(line) > maxBytes {
			truncated = true
			if b.Len() == 0 {
				// Even the first selected line exceeds maxBytes; truncate cleanly on a UTF-8 boundary.
				b.WriteString(truncateUTF8Bytes(line, maxBytes))
				actualEnd = i + 1
			}
			break
		}
		b.WriteString(line)
		actualEnd = i + 1
	}

	return b.String(), totalLines, offset, actualEnd, truncated
}

func splitLinesPreserveEnding(s string) []string {
	var lines []string
	for len(s) > 0 {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			lines = append(lines, s)
			break
		}
		lines = append(lines, s[:idx+1])
		s = s[idx+1:]
	}
	return lines
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
