package workspace

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultDirPerm    os.FileMode = 0o750
	defaultFilePerm   os.FileMode = 0o600
	binarySniffBytes              = 8192
	maxRelockAttempts             = 3
	maxSymlinkHops                = 40
)

type pathLockEntry struct {
	mu   sync.RWMutex
	refs int
}

// Process-wide canonical path lock table shared across all Manager instances in the same process.
// Entries are reference-counted and evicted immediately when refs reaches zero.
var (
	sharedLocksMu sync.Mutex
	sharedLocks   = make(map[string]*pathLockEntry)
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
	RelPath          string `json:"rel_path"`
	ResolvedTarget   string `json:"resolved_target"`
	Content          string `json:"content"`
	Version          string `json:"version"`
	TotalLines       int    `json:"total_lines"`
	StartLine        int    `json:"start_line"`
	EndLine          int    `json:"end_line"`
	NextOffset       int    `json:"next_offset"`
	SizeBytes        int64  `json:"size_bytes"`
	IsBinary         bool   `json:"is_binary"`
	Truncated        bool   `json:"truncated"`
	WrappedLongLines bool   `json:"wrapped_long_lines,omitempty"`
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
	ReplaceAll      bool   // When false, requires OldText to match exactly once (including overlapping checks).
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
		return nil, wrapWorkspaceMissing(resolved.Source, resolved.RootPath, err)
	}
	realRoot, err := filepath.EvalSymlinks(resolved.RootPath)
	if err != nil {
		_ = root.Close()
		return nil, wrapWorkspaceMissing(resolved.Source, resolved.RootPath, err)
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

	resolvedDir, err := resolveRelPathInRoot(h.root, h.realRoot, relDir, true)
	if err != nil {
		return ListDirResult{}, err
	}
	if !resolvedDir.Exists {
		return ListDirResult{}, fmt.Errorf("%w: %s", ErrFileNotFound, relDir)
	}
	if !resolvedDir.IsDir {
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
	if err := walkWorkspaceDir(
		c, h.root, h.realRoot, resolvedDir.CanonicalRel, relDir,
		1, req.Recursive, req.MaxDepth, maxEntries, ignored, &entries, &truncated,
	); err != nil {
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
	canonDir string,
	displayDir string,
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
	f, err := root.Open(canonDir)
	if err != nil {
		return classifyRootErr(displayDir, err)
	}
	rawEntries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return fmt.Errorf("read directory %s: %w", displayDir, readErr)
	}

	type levelItem struct {
		entry    DirEntry
		canonRel string
	}
	resolvedLevel := make([]levelItem, 0, len(rawEntries))
	for _, de := range rawEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := de.Name()
		if _, skip := ignored[name]; skip {
			continue
		}
		entryDisplayRel := name
		if displayDir != "." {
			entryDisplayRel = path.Join(displayDir, name)
		}
		entryCanonRel := name
		if canonDir != "." {
			entryCanonRel = path.Join(canonDir, name)
		}

		isSymlink := de.Type()&os.ModeSymlink != 0
		var info os.FileInfo
		if isSymlink {
			// Skip symlinks that escape the workspace root (including multi-hop dangling/bouncing links)
			// or are broken; never traverse out of root.
			res, err := resolveRelPathInRoot(root, realRoot, entryCanonRel, true)
			if err != nil || !res.Exists || res.Info == nil {
				continue
			}
			info = res.Info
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
		resolvedLevel = append(resolvedLevel, levelItem{
			entry: DirEntry{
				Name:           name,
				RelPath:        entryDisplayRel,
				ResolvedTarget: FormatResolvedTarget(entryDisplayRel),
				IsDir:          info.IsDir(),
				IsSymlink:      isSymlink,
				SizeBytes:      size,
				ModTime:        info.ModTime().UTC(),
			},
			canonRel: entryCanonRel,
		})
	}

	// Deterministic strict weak ordering per directory: directories first, then lexicographical Name.
	slices.SortFunc(resolvedLevel, func(a, b levelItem) int {
		if a.entry.IsDir != b.entry.IsDir {
			if a.entry.IsDir {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.entry.Name, b.entry.Name)
	})

	for _, item := range resolvedLevel {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(*out) >= maxEntries {
			*truncated = true
			return nil
		}
		*out = append(*out, item.entry)

		// Recurse only into real subdirectories (never symlinked directories to prevent cycles/escapes).
		if recursive && item.entry.IsDir && !item.entry.IsSymlink && (maxDepth <= 0 || depth < maxDepth) {
			if err := walkWorkspaceDir(
				ctx, root, realRoot, item.canonRel, item.entry.RelPath,
				depth+1, recursive, maxDepth, maxEntries, ignored, out, truncated,
			); err != nil {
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

// ReadFile reads a line-ranged slice of a file inside the bound (or scratch) workspace root and returns
// its full-file SHA-256 version fingerprint for subsequent optimistic writes/edits. req.Path must be a
// workspace-relative path confined to the root (used by the read-only Files HTTP API). Tool file access
// uses ReadPath instead.
func (m *Manager) ReadFile(ctx context.Context, req ReadFileRequest) (ReadFileResult, error) {
	if req.Offset < 0 || req.Limit < 0 || req.MaxBytes < 0 {
		return ReadFileResult{}, fmt.Errorf("%w: offset, limit, and max_bytes must be >= 0", ErrInvalidInput)
	}
	t, err := m.workspaceTarget(ctx, req.SessionID, req.ProjectID, req.Path)
	if err != nil {
		return ReadFileResult{}, err
	}
	defer t.close()
	return m.readTarget(t, req)
}

// ReadPath reads a line-ranged slice of a local file addressed with tool path semantics (#148, aligned
// with pi): relative paths resolve against the session working directory, while absolute and
// "~"-prefixed paths are used directly without any workspace fence.
func (m *Manager) ReadPath(ctx context.Context, req ReadFileRequest) (ReadFileResult, error) {
	if req.Offset < 0 || req.Limit < 0 || req.MaxBytes < 0 {
		return ReadFileResult{}, fmt.Errorf("%w: offset, limit, and max_bytes must be >= 0", ErrInvalidInput)
	}
	t, err := m.hostTarget(ctx, req.SessionID, req.ProjectID, req.Path)
	if err != nil {
		return ReadFileResult{}, err
	}
	defer t.close()
	return m.readTarget(t, req)
}

func (m *Manager) readTarget(t fileTarget, req ReadFileRequest) (ReadFileResult, error) {
	h, relPath, display := t.h, t.rel, t.display
	resolved, err := resolveRelPathInRoot(h.root, h.realRoot, relPath, true)
	if err != nil {
		return ReadFileResult{}, err
	}
	if !resolved.Exists {
		return ReadFileResult{}, fmt.Errorf("%w: %s", ErrFileNotFound, display)
	}
	if resolved.IsDir || resolved.CanonicalRel == "." {
		return ReadFileResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, display)
	}

	lockKey := lockKeyForCanonical(h.realRoot, resolved.CanonicalRel)
	unlock := lockRead(lockKey)
	defer unlock()

	// Re-resolve inside the read lock in case a symlink target changed concurrently.
	actual, err := resolveRelPathInRoot(h.root, h.realRoot, relPath, true)
	if err != nil {
		return ReadFileResult{}, err
	}
	if !actual.Exists {
		return ReadFileResult{}, fmt.Errorf("%w: %s", ErrFileNotFound, display)
	}
	if actual.IsDir || actual.CanonicalRel == "." {
		return ReadFileResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, display)
	}

	data, info, err := readRegularFileBounded(h.root, actual.CanonicalRel, display, m.maxReadBytes)
	if err != nil {
		return ReadFileResult{}, err
	}

	version := ContentVersion(data)
	sizeBytes := info.Size()
	if isBinaryContent(data) {
		return ReadFileResult{
			RelPath:        display,
			ResolvedTarget: t.resolvedTarget,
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

	sliced := sliceTextLines(string(data), offset, limit, maxBytes)
	return ReadFileResult{
		RelPath:          display,
		ResolvedTarget:   t.resolvedTarget,
		Content:          sliced.content,
		Version:          version,
		TotalLines:       sliced.totalLines,
		StartLine:        sliced.startLine,
		EndLine:          sliced.endLine,
		NextOffset:       sliced.nextOffset,
		SizeBytes:        sizeBytes,
		IsBinary:         false,
		Truncated:        sliced.truncated,
		WrappedLongLines: sliced.wrappedLongLines,
	}, nil
}

// WriteFile atomically creates or overwrites a file inside the bound (or scratch) workspace root under a
// path-level lock. req.Path must be workspace-relative and confined to the root. Tool file access uses
// WritePath instead.
//
// Invariant #5 §3.2 #8: when CreateOnly is true on an existing entry, or ExpectedVersion does not match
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
	t := fileTarget{h: h, rel: relPath, display: relPath, resolvedTarget: FormatResolvedTarget(relPath)}
	defer t.close()
	return m.writeTarget(t, req)
}

// WritePath atomically creates or overwrites a local file addressed with tool path semantics (#148):
// relative to the session working directory, absolute, or "~"-prefixed, without a workspace fence.
// Missing parent directories are created. Invariant #8 version checks are identical to WriteFile.
func (m *Manager) WritePath(ctx context.Context, req WriteFileRequest) (WriteFileResult, error) {
	if int64(len(req.Content)) > m.maxWriteBytes {
		return WriteFileResult{}, fmt.Errorf("%w: write content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, len(req.Content), m.maxWriteBytes)
	}
	t, err := m.hostTarget(ctx, req.SessionID, req.ProjectID, req.Path)
	if err != nil {
		return WriteFileResult{}, err
	}
	defer t.close()
	return m.writeTarget(t, req)
}

func (m *Manager) writeTarget(t fileTarget, req WriteFileRequest) (WriteFileResult, error) {
	h, relPath, display := t.h, t.rel, t.display
	if relPath == "." {
		return WriteFileResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, display)
	}
	var result WriteFileResult
	err := withWriteLock(h.root, h.realRoot, relPath, func(resolved resolvedRelPath) error {
		var (
			created       bool
			oldContent    string
			prevVersion   string
			canonWriteRel string
			perm          = defaultFilePerm
		)

		linfo, lerr := h.root.Lstat(relPath)
		switch {
		case lerr == nil:
			if linfo.IsDir() || (resolved.Exists && resolved.IsDir) || resolved.CanonicalRel == "." {
				return fmt.Errorf("%w: %s", ErrIsDirectory, display)
			}
			// Check CreateOnly before dangling-symlink / content checks so any occupied path
			// consistently reports ErrVersionConflict.
			if req.CreateOnly {
				return fmt.Errorf("%w: file %q already exists", ErrVersionConflict, display)
			}
			if linfo.Mode()&os.ModeSymlink != 0 && !resolved.Exists {
				return fmt.Errorf("%w: %q is a dangling symlink; write the target path directly or remove the symlink", ErrInvalidInput, display)
			}
			if !resolved.Mode.IsRegular() {
				return fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, display)
			}

			oldBytes, statInfo, err := readRegularFileBounded(h.root, resolved.CanonicalRel, display, m.maxReadBytes)
			if err != nil {
				return err
			}
			currentVersion := ContentVersion(oldBytes)
			if req.ExpectedVersion != "" && req.ExpectedVersion != currentVersion {
				return &VersionConflictError{
					Path:            display,
					ExpectedVersion: req.ExpectedVersion,
					CurrentVersion:  currentVersion,
				}
			}
			created = false
			oldContent = string(oldBytes)
			prevVersion = currentVersion
			canonWriteRel = resolved.CanonicalRel
			if modePerm := statInfo.Mode().Perm(); modePerm != 0 {
				perm = modePerm
			}

		case errors.Is(lerr, os.ErrNotExist):
			if err := ensureParentDirs(h.root, h.realRoot, path.Dir(relPath), false); err != nil {
				return err
			}
			if req.ExpectedVersion != "" {
				return &VersionConflictError{
					Path:            display,
					ExpectedVersion: req.ExpectedVersion,
					Missing:         true,
				}
			}
			if err := ensureParentDirs(h.root, h.realRoot, path.Dir(relPath), true); err != nil {
				return err
			}
			post, err := resolveRelPathInRoot(h.root, h.realRoot, relPath, true)
			if err != nil {
				return err
			}
			if post.CanonicalRel == "." {
				return fmt.Errorf("%w: %s", ErrIsDirectory, display)
			}
			canonWriteRel = post.CanonicalRel
			created = true

		default:
			return classifyRootErr(display, lerr)
		}

		newBytes := []byte(req.Content)
		if err := atomicWriteSyncedInRoot(h.root, h.realRoot, canonWriteRel, newBytes, perm); err != nil {
			return err
		}

		newVersion := ContentVersion(newBytes)
		diff := BuildUnifiedDiff(display, oldContent, req.Content, created)
		result = WriteFileResult{
			RelPath:         display,
			ResolvedTarget:  t.resolvedTarget,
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

// EditFile performs an optimistic-locked exact text replacement on an existing text file inside the bound
// (or scratch) workspace root, writing the updated content atomically and returning a standard unified
// diff + stable EditDiffRef. Tool file access uses EditPath instead.
func (m *Manager) EditFile(ctx context.Context, req EditFileRequest) (EditFileResult, error) {
	if err := validateEditRequest(req); err != nil {
		return EditFileResult{}, err
	}
	t, err := m.workspaceTarget(ctx, req.SessionID, req.ProjectID, req.Path)
	if err != nil {
		return EditFileResult{}, err
	}
	defer t.close()
	return m.editTarget(t, req)
}

// EditPath performs EditFile semantics on a local file addressed with tool path semantics (#148):
// relative to the session working directory, absolute, or "~"-prefixed, without a workspace fence.
func (m *Manager) EditPath(ctx context.Context, req EditFileRequest) (EditFileResult, error) {
	if err := validateEditRequest(req); err != nil {
		return EditFileResult{}, err
	}
	t, err := m.hostTarget(ctx, req.SessionID, req.ProjectID, req.Path)
	if err != nil {
		return EditFileResult{}, err
	}
	defer t.close()
	return m.editTarget(t, req)
}

func validateEditRequest(req EditFileRequest) error {
	if req.OldText == "" {
		return fmt.Errorf("%w: old_text is required", ErrInvalidInput)
	}
	if req.OldText == req.NewText {
		return fmt.Errorf("%w: old_text and new_text are identical", ErrInvalidInput)
	}
	return nil
}

func (m *Manager) editTarget(t fileTarget, req EditFileRequest) (EditFileResult, error) {
	h, relPath, display := t.h, t.rel, t.display
	var result EditFileResult
	err := withWriteLock(h.root, h.realRoot, relPath, func(resolved resolvedRelPath) error {
		if !resolved.Exists {
			return fmt.Errorf("%w: %s", ErrFileNotFound, display)
		}
		if resolved.IsDir || resolved.CanonicalRel == "." {
			return fmt.Errorf("%w: %s", ErrIsDirectory, display)
		}
		if !resolved.Mode.IsRegular() {
			return fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, display)
		}

		oldBytes, statInfo, err := readRegularFileBounded(h.root, resolved.CanonicalRel, display, m.maxReadBytes)
		if err != nil {
			return err
		}
		if isBinaryContent(oldBytes) {
			return fmt.Errorf("%w: %s", ErrBinaryFile, display)
		}

		currentVersion := ContentVersion(oldBytes)
		if req.ExpectedVersion != "" && req.ExpectedVersion != currentVersion {
			return &VersionConflictError{
				Path:            display,
				ExpectedVersion: req.ExpectedVersion,
				CurrentVersion:  currentVersion,
			}
		}

		oldContent := string(oldBytes)
		firstIdx := strings.Index(oldContent, req.OldText)
		if firstIdx < 0 {
			return fmt.Errorf("%w: %s", ErrEditTargetNotFound, display)
		}

		var (
			newContent   string
			replacements int
		)
		if req.ReplaceAll {
			matchCount := strings.Count(oldContent, req.OldText)
			if err := checkReplacedSizeLimit(len(oldContent), len(req.OldText), len(req.NewText), matchCount, m.maxWriteBytes); err != nil {
				return err
			}
			newContent = strings.ReplaceAll(oldContent, req.OldText, req.NewText)
			replacements = matchCount
		} else {
			// Detect overlapping matches (e.g., OldText "aa" in "aaa") as ambiguous for single edits.
			if strings.Contains(oldContent[firstIdx+1:], req.OldText) {
				return fmt.Errorf("%w: %s (multiple matches)", ErrEditTargetAmbiguous, display)
			}
			if err := checkReplacedSizeLimit(len(oldContent), len(req.OldText), len(req.NewText), 1, m.maxWriteBytes); err != nil {
				return err
			}
			newContent = oldContent[:firstIdx] + req.NewText + oldContent[firstIdx+len(req.OldText):]
			replacements = 1
		}

		perm := defaultFilePerm
		if modePerm := statInfo.Mode().Perm(); modePerm != 0 {
			perm = modePerm
		}
		newBytes := []byte(newContent)
		if err := atomicWriteSyncedInRoot(h.root, h.realRoot, resolved.CanonicalRel, newBytes, perm); err != nil {
			return err
		}

		newVersion := ContentVersion(newBytes)
		diff := BuildUnifiedDiff(display, oldContent, newContent, false)
		result = EditFileResult{
			RelPath:         display,
			ResolvedTarget:  t.resolvedTarget,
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

// checkReplacedSizeLimit verifies that replacing count occurrences of oldLen with newLen
// in a string of baseLen bytes does not exceed maxWriteBytes, without risking integer overflow.
func checkReplacedSizeLimit(baseLen, oldLen, newLen, count int, maxWriteBytes int64) error {
	base := int64(baseLen)
	delta := int64(newLen) - int64(oldLen)
	if delta > 0 {
		avail := maxWriteBytes - base
		if avail < 0 || int64(count) > avail/delta {
			return fmt.Errorf("%w: edited content exceeds limit (%d bytes)", ErrFileTooLarge, maxWriteBytes)
		}
		return nil
	}
	finalLen := base + int64(count)*delta
	if finalLen > maxWriteBytes {
		return fmt.Errorf("%w: edited content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, finalLen, maxWriteBytes)
	}
	return nil
}

// withWriteLock acquires the process-wide canonical path write lock, re-validating symlink
// resolution inside a deferred-unlock closure so concurrent symlink swaps retry safely and
// panics in fn can never leak the lock.
func withWriteLock(root *os.Root, realRoot, relPath string, fn func(resolved resolvedRelPath) error) error {
	for attempt := 0; attempt < maxRelockAttempts; attempt++ {
		initial, err := resolveRelPathInRoot(root, realRoot, relPath, true)
		if err != nil {
			return err
		}
		key := lockKeyForCanonical(realRoot, initial.CanonicalRel)

		retry, runErr := func() (bool, error) {
			unlock := lockWrite(key)
			defer unlock()

			actual, err := resolveRelPathInRoot(root, realRoot, relPath, true)
			if err != nil {
				return false, err
			}
			actualKey := lockKeyForCanonical(realRoot, actual.CanonicalRel)
			if actualKey != key {
				return true, nil
			}
			return false, fn(actual)
		}()
		if !retry {
			return runErr
		}
	}
	return fmt.Errorf("%w: target path %q changed concurrently while acquiring lock", ErrVersionConflict, relPath)
}

func lockKeyForCanonical(realRoot, canonRel string) string {
	if canonRel == "." || canonRel == "" {
		return realRoot
	}
	return filepath.Join(realRoot, filepath.FromSlash(canonRel))
}

func lockRead(key string) func() {
	entry := acquirePathEntry(key)
	entry.mu.RLock()
	return func() {
		entry.mu.RUnlock()
		releasePathEntry(key, entry)
	}
}

func lockWrite(key string) func() {
	entry := acquirePathEntry(key)
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		releasePathEntry(key, entry)
	}
}

func acquirePathEntry(key string) *pathLockEntry {
	sharedLocksMu.Lock()
	defer sharedLocksMu.Unlock()
	entry, ok := sharedLocks[key]
	if !ok {
		entry = &pathLockEntry{}
		sharedLocks[key] = entry
	}
	entry.refs++
	return entry
}

func releasePathEntry(key string, entry *pathLockEntry) {
	sharedLocksMu.Lock()
	defer sharedLocksMu.Unlock()
	entry.refs--
	if entry.refs == 0 && sharedLocks[key] == entry {
		delete(sharedLocks, key)
	}
}

type resolvedRelPath struct {
	CanonicalRel string
	Exists       bool
	IsDir        bool
	Mode         os.FileMode
	Info         os.FileInfo
	HitSymlink   bool
	FinalSymlink bool
	Dangling     bool
}

// resolveRelPathInRoot resolves relPath hop-by-hop inside root using a relative directory stack
// enforcing RESOLVE_BENEATH semantics:
//   - any absolute symlink target, control character, or Windows drive prefix is rejected;
//   - any ".." when stack depth is 0 immediately returns ErrPathEscape (blocking multi-hop
//     dangling trampolines and bounce-back symlinks that temporarily leave the workspace root);
//   - symlink loops exceeding maxSymlinkHops return ErrPathEscape;
//   - valid symlinks resolving to the workspace root itself normalize to CanonicalRel "." so
//     callers never pass root-targeting symlinks directly to Go 1.24.0 os.Root.Stat/Open.
func resolveRelPathInRoot(root *os.Root, realRoot, relPath string, followFinal bool) (resolvedRelPath, error) {
	if relPath == "." || relPath == "" {
		info, err := root.Stat(".")
		if err != nil {
			return resolvedRelPath{}, classifyRootErr(".", err)
		}
		return resolvedRelPath{
			CanonicalRel: ".",
			Exists:       true,
			IsDir:        info.IsDir(),
			Mode:         info.Mode(),
			Info:         info,
		}, nil
	}

	queue := strings.Split(relPath, "/")
	stack := make([]string, 0, len(queue))
	hops := 0
	hitSymlink := false
	finalSymlink := false
	missing := false
	var lastInfo os.FileInfo
	// Beneath a filesystem root (tool host paths, #148) there is nothing to escape: ".." at the root
	// stays at the root and absolute symlink targets on the same volume restart resolution from it.
	fsRoot := isFilesystemRoot(realRoot)

	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(stack) == 0 {
				if fsRoot {
					continue
				}
				return resolvedRelPath{}, fmt.Errorf("%w: path %q traverses above workspace root", ErrPathEscape, relPath)
			}
			stack = stack[:len(stack)-1]
			lastInfo = nil
			continue
		}
		if missing {
			stack = append(stack, seg)
			continue
		}

		nextRel := joinStackSeg(stack, seg)
		linfo, lerr := root.Lstat(nextRel)
		if lerr != nil {
			if isEscapeErr(lerr) {
				return resolvedRelPath{}, fmt.Errorf("%w: %s: %w", ErrPathEscape, relPath, lerr)
			}
			if errors.Is(lerr, os.ErrNotExist) {
				missing = true
				lastInfo = nil
				stack = append(stack, seg)
				continue
			}
			return resolvedRelPath{}, classifyRootErr(nextRel, lerr)
		}

		if linfo.Mode()&os.ModeSymlink != 0 {
			if len(queue) == 0 && !followFinal {
				stack = append(stack, seg)
				lastInfo = linfo
				hitSymlink = true
				finalSymlink = true
				break
			}
			if len(queue) == 0 && !hitSymlink {
				finalSymlink = true
			}
			hitSymlink = true
			hops++
			if hops > maxSymlinkHops {
				return resolvedRelPath{}, fmt.Errorf("%w: symlink loop or depth limit exceeded for %q", ErrPathEscape, relPath)
			}

			linkOS := filepath.Join(realRoot, filepath.FromSlash(nextRel))
			linkTarget, err := os.Readlink(linkOS)
			if err != nil {
				return resolvedRelPath{}, fmt.Errorf("%w: symlink %q cannot be inspected", ErrPathEscape, nextRel)
			}
			if linkTarget == "" || strings.ContainsAny(linkTarget, "\x00\r\n") {
				return resolvedRelPath{}, fmt.Errorf("%w: invalid symlink target at %q", ErrPathEscape, nextRel)
			}
			if filepath.IsAbs(linkTarget) || strings.HasPrefix(linkTarget, "/") || strings.HasPrefix(linkTarget, "\\") || hasWindowsDrivePrefix(linkTarget) {
				vol := filepath.VolumeName(linkTarget)
				if !fsRoot || !strings.EqualFold(vol, filepath.VolumeName(realRoot)) {
					return resolvedRelPath{}, fmt.Errorf("%w: absolute symlink %q is forbidden", ErrPathEscape, nextRel)
				}
				stack = stack[:0]
				linkTarget = strings.TrimLeft(linkTarget[len(vol):], `/\`)
			}

			linkParts := strings.Split(strings.ReplaceAll(linkTarget, "\\", "/"), "/")
			nextQueue := make([]string, 0, len(linkParts)+len(queue))
			nextQueue = append(nextQueue, linkParts...)
			nextQueue = append(nextQueue, queue...)
			queue = nextQueue
			lastInfo = nil
			continue
		}

		if !linfo.IsDir() && len(queue) > 0 {
			if !fsRoot && queueEscapesDepth(len(stack)+1, queue) {
				return resolvedRelPath{}, fmt.Errorf("%w: path %q traverses above workspace root", ErrPathEscape, relPath)
			}
			return resolvedRelPath{}, fmt.Errorf("%w: %s is not a directory", ErrNotDirectory, nextRel)
		}

		stack = append(stack, seg)
		lastInfo = linfo
	}

	canonRel := stackToRel(stack)
	if missing {
		return resolvedRelPath{
			CanonicalRel: canonRel,
			Exists:       false,
			HitSymlink:   hitSymlink,
			FinalSymlink: finalSymlink,
			Dangling:     hitSymlink,
		}, nil
	}

	if lastInfo == nil {
		var err error
		if canonRel == "." {
			lastInfo, err = root.Stat(".")
		} else {
			lastInfo, err = root.Lstat(canonRel)
		}
		if err != nil {
			return resolvedRelPath{}, classifyRootErr(canonRel, err)
		}
	}

	return resolvedRelPath{
		CanonicalRel: canonRel,
		Exists:       true,
		IsDir:        lastInfo.IsDir(),
		Mode:         lastInfo.Mode(),
		Info:         lastInfo,
		HitSymlink:   hitSymlink,
		FinalSymlink: finalSymlink,
	}, nil
}

func queueEscapesDepth(depth int, queue []string) bool {
	d := depth
	for _, seg := range queue {
		switch seg {
		case "", ".":
			continue
		case "..":
			if d == 0 {
				return true
			}
			d--
		default:
			d++
		}
	}
	return false
}

func joinStackSeg(stack []string, seg string) string {
	if len(stack) == 0 {
		return seg
	}
	return strings.Join(stack, "/") + "/" + seg
}

func stackToRel(stack []string) string {
	if len(stack) == 0 {
		return "."
	}
	return strings.Join(stack, "/")
}

// ensureParentDirs validates every existing parent directory component along parentRel
// (rejecting escaping symlinks, dangling parent symlinks, and non-directory parents),
// and optionally creates missing subdirectories inside root when create is true.
func ensureParentDirs(root *os.Root, realRoot, parentRel string, create bool) error {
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
				res, err := resolveRelPathInRoot(root, realRoot, cur, true)
				if err != nil {
					return err
				}
				if !res.Exists {
					return fmt.Errorf("%w: parent %q is a dangling symlink", ErrInvalidInput, cur)
				}
				if !res.IsDir {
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
			return classifyRootErr(cur, lerr)
		}
		if !create {
			return nil
		}
		if err := root.Mkdir(cur, defaultDirPerm); err != nil && !errors.Is(err, os.ErrExist) {
			return classifyRootErr(cur, err)
		}
	}
	return nil
}

func classifyRootErr(relPath string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPathEscape) || errors.Is(err, ErrNotDirectory) || errors.Is(err, ErrIsDirectory) ||
		errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrFileNotFound) {
		return err
	}
	if isEscapeErr(err) {
		return fmt.Errorf("%w: %s: %w", ErrPathEscape, relPath, err)
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrFileNotFound, relPath)
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "not a directory") {
		return fmt.Errorf("%w: %s: %w", ErrNotDirectory, relPath, err)
	}
	if strings.Contains(msg, "is a directory") {
		return fmt.Errorf("%w: %s: %w", ErrIsDirectory, relPath, err)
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

func readRegularFileBounded(root *os.Root, canonRel, displayRel string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if canonRel == "." || canonRel == "" {
		return nil, nil, fmt.Errorf("%w: %s", ErrIsDirectory, displayRel)
	}
	f, err := openRegularFileNoBlock(root, canonRel)
	if err != nil {
		return nil, nil, classifyRootErr(displayRel, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", displayRel, err)
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("%w: %s", ErrIsDirectory, displayRel)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, displayRel)
	}
	if info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s (%d bytes) exceeds read limit (%d bytes)", ErrFileTooLarge, displayRel, info.Size(), maxBytes)
	}

	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	data, err := io.ReadAll(io.LimitReader(f, readLimit))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", displayRel, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds read limit (%d bytes)", ErrFileTooLarge, displayRel, maxBytes)
	}
	return data, info, nil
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

type textSlice struct {
	content          string
	totalLines       int
	startLine        int
	endLine          int
	nextOffset       int
	truncated        bool
	wrappedLongLines bool
}

// sliceTextLines paginates text by 1-based offset/limit within maxBytes. Any physical line longer
// than maxBytes is softly wrapped at UTF-8 rune boundaries into sequential chunks (aligned with
// pkg/tools.FSBlobReader) so callers can always resume losslessly via nextOffset without skipping
// unread tails.
func sliceTextLines(text string, offset, limit, maxBytes int) textSlice {
	if text == "" {
		return textSlice{}
	}
	lines, wrapped := splitWrappedLinesPreserveEnding(text, maxBytes)
	totalLines := len(lines)
	if offset > totalLines {
		return textSlice{
			totalLines:       totalLines,
			wrappedLongLines: wrapped,
		}
	}

	startIdx := offset - 1
	endIdx := startIdx + min(limit, totalLines-startIdx)

	var b strings.Builder
	actualEnd := startIdx
	for i := startIdx; i < endIdx; i++ {
		line := lines[i]
		if b.Len() > 0 && b.Len()+len(line) > maxBytes {
			break
		}
		b.WriteString(line)
		actualEnd = i + 1
	}

	truncated := actualEnd < totalLines
	nextOffset := 0
	if truncated && actualEnd > 0 {
		nextOffset = actualEnd + 1
	}
	return textSlice{
		content:          b.String(),
		totalLines:       totalLines,
		startLine:        offset,
		endLine:          actualEnd,
		nextOffset:       nextOffset,
		truncated:        truncated,
		wrappedLongLines: wrapped,
	}
}

func splitWrappedLinesPreserveEnding(s string, maxBytes int) ([]string, bool) {
	rawLines := splitLinesPreserveEnding(s)
	if maxBytes <= 0 {
		return rawLines, false
	}
	var (
		out     []string
		wrapped bool
	)
	for _, line := range rawLines {
		if len(line) <= maxBytes {
			out = append(out, line)
			continue
		}
		wrapped = true
		rem := line
		for len(rem) > maxBytes {
			cut := utf8SafeCut(rem, maxBytes)
			out = append(out, rem[:cut])
			rem = rem[cut:]
		}
		if len(rem) > 0 {
			out = append(out, rem)
		}
	}
	return out, wrapped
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

// utf8SafeCut returns the largest UTF-8 rune-aligned byte prefix length <= maxBytes, always
// advancing at least one rune so splitting makes forward progress even when maxBytes is smaller
// than a multi-byte UTF-8 sequence.
func utf8SafeCut(s string, maxBytes int) int {
	if len(s) <= maxBytes {
		return len(s)
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		_, size := utf8.DecodeRuneInString(s)
		return size
	}
	return n
}
