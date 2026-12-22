package knowledge

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// MemoryScope identifies whether a memory file lives in global or project-isolated storage.
type MemoryScope string

const (
	// DefaultMaxMemoryFileBytes is the default maximum size for a single Markdown memory file (1 MiB).
	DefaultMaxMemoryFileBytes int64       = 1 << 20
	memoryDirPerm             os.FileMode = 0o750
	// ScopeGlobal stores user-wide personal memories under <HomeDir>/memory/global/.
	ScopeGlobal MemoryScope = "global"
	// ScopeProject stores project-scoped memories under <HomeDir>/memory/projects/<project_id>/.
	ScopeProject MemoryScope = "project"
)

// IsValid reports whether s is a supported MemoryScope.
func (s MemoryScope) IsValid() bool { return s == ScopeGlobal || s == ScopeProject }

// SessionProjectResolver resolves the project_id associated with a session_id ("" if unbound).
type SessionProjectResolver func(ctx context.Context, sessionID string) (string, error)

// MemoryStore defines the pluggable persistence contract for white-box Markdown memories.
type MemoryStore interface {
	List(ctx context.Context, req ListMemoryRequest) (ListMemoryResult, error)
	Read(ctx context.Context, req ReadMemoryRequest) (ReadMemoryResult, error)
	Write(ctx context.Context, req WriteMemoryRequest) (WriteMemoryResult, error)
	Edit(ctx context.Context, req EditMemoryRequest) (EditMemoryResult, error)
	Delete(ctx context.Context, req DeleteMemoryRequest) error
}

// ListMemoryRequest selects a memory scope to enumerate.
type ListMemoryRequest struct {
	Scope                MemoryScope
	ProjectID, SessionID string
}

// MemoryEntry describes one Markdown file inside a memory scope.
type MemoryEntry struct {
	Scope     MemoryScope `json:"scope"`
	ProjectID string      `json:"project_id,omitempty"`
	RelPath   string      `json:"path"`
	URI       string      `json:"uri"`
	Version   string      `json:"version"`
	SizeBytes int64       `json:"size_bytes"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// ListMemoryResult returns deterministically ordered Markdown memory entries for a scope.
type ListMemoryResult struct {
	Scope     MemoryScope   `json:"scope"`
	ProjectID string        `json:"project_id,omitempty"`
	Items     []MemoryEntry `json:"items"`
}

// ReadMemoryRequest identifies a single Markdown memory file to read.
type ReadMemoryRequest struct {
	Scope                         MemoryScope
	ProjectID, SessionID, RelPath string
}

// ReadMemoryResult returns full Markdown content and optimistic-lock version metadata.
type ReadMemoryResult struct {
	Scope     MemoryScope `json:"scope"`
	ProjectID string      `json:"project_id,omitempty"`
	RelPath   string      `json:"path"`
	URI       string      `json:"uri"`
	Content   string      `json:"content"`
	Version   string      `json:"version"`
	SizeBytes int64       `json:"size_bytes"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// WriteMemoryRequest configures an atomic create or optimistic-locked overwrite of a memory file.
type WriteMemoryRequest struct {
	Scope                                                   MemoryScope
	ProjectID, SessionID, RelPath, Content, ExpectedVersion string
	CreateOnly, SaveConflictDraft                           bool
}

// WriteMemoryResult reports the outcome of a memory write.
type WriteMemoryResult struct {
	Scope           MemoryScope `json:"scope"`
	ProjectID       string      `json:"project_id,omitempty"`
	RelPath         string      `json:"path"`
	URI             string      `json:"uri"`
	Created         bool        `json:"created"`
	PreviousVersion string      `json:"previous_version,omitempty"`
	Version         string      `json:"version"`
	BytesWritten    int         `json:"bytes_written"`
}

// EditMemoryRequest configures an exact text replacement on an existing memory file.
type EditMemoryRequest struct {
	Scope                                                            MemoryScope
	ProjectID, SessionID, RelPath, OldText, NewText, ExpectedVersion string
	ReplaceAll                                                       bool
}

// EditMemoryResult reports the outcome of a memory edit.
type EditMemoryResult struct {
	Scope           MemoryScope `json:"scope"`
	ProjectID       string      `json:"project_id,omitempty"`
	RelPath         string      `json:"path"`
	URI             string      `json:"uri"`
	PreviousVersion string      `json:"previous_version"`
	Version         string      `json:"version"`
	Replacements    int         `json:"replacements"`
}

// DeleteMemoryRequest identifies a memory file to permanently remove under version check.
type DeleteMemoryRequest struct {
	Scope                                          MemoryScope
	ProjectID, SessionID, RelPath, ExpectedVersion string
}

// FileMemoryStoreConfig configures the default local-filesystem MemoryStore rooted at RootDir.
type FileMemoryStoreConfig struct {
	RootDir          string
	SessionProject   SessionProjectResolver
	KnownSecrets     []string
	KnownSecretsFunc KnownSecretsFunc
	MaxFileBytes     int64
}

// FileMemoryStore implements MemoryStore over <RootDir>/global/ and <RootDir>/projects/<project_id>/
// with content SHA-256 optimistic locking, process-wide path-level RWMutex, and fsync+rename writes.
type FileMemoryStore struct {
	rootDir        string
	sessionProject SessionProjectResolver
	secrets        *secretDetector
	maxFileBytes   int64
}

var (
	_             MemoryStore = (*FileMemoryStore)(nil)
	memoryLocksMu sync.Mutex
	memoryLocks   = make(map[string]*pathLockEntry)
)

type pathLockEntry struct {
	mu   sync.RWMutex
	refs int
}

// NewFileMemoryStore validates cfg and constructs a local-directory FileMemoryStore.
func NewFileMemoryStore(cfg FileMemoryStoreConfig) (*FileMemoryStore, error) {
	root := strings.TrimSpace(cfg.RootDir)
	if root == "" || cfg.MaxFileBytes < 0 {
		return nil, fmt.Errorf("%w: valid memory root directory and non-negative max_file_bytes required", ErrInvalidConfig)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve memory root: %w", ErrInvalidConfig, err)
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxMemoryFileBytes
	}
	return &FileMemoryStore{rootDir: filepath.Clean(absRoot), sessionProject: cfg.SessionProject, secrets: newSecretDetector(cfg.KnownSecrets, cfg.KnownSecretsFunc), maxFileBytes: maxBytes}, nil
}

// FormatMemoryURI formats a scope and normalized relative path as "memory://<scope>/<rel>".
func FormatMemoryURI(scope MemoryScope, relPath string) string {
	return "memory://" + string(scope) + "/" + relPath
}

// ParseMemoryURI parses "memory://global/a.md", "memory:project/a.md", or "global/a.md".
func ParseMemoryURI(raw string) (MemoryScope, string, error) {
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return "", "", fmt.Errorf("%w: invalid memory URI", ErrInvalidPath)
	}
	trimmed := strings.TrimSpace(raw)
	for _, pfx := range []string{"memory://", "memory:"} {
		if rest, ok := strings.CutPrefix(trimmed, pfx); ok {
			trimmed = rest
			break
		}
	}
	scopeStr, rel, ok := strings.Cut(strings.ReplaceAll(trimmed, `\`, "/"), "/")
	if !ok || !MemoryScope(scopeStr).IsValid() {
		return "", "", fmt.Errorf("%w: memory target %q must use global/<path>.md or project/<path>.md", ErrInvalidPath, raw)
	}
	norm, err := NormalizeMemoryRelPath(rel)
	return MemoryScope(scopeStr), norm, err
}

// NormalizeMemoryRelPath validates and canonicalizes a memory-relative .md path.
func NormalizeMemoryRelPath(raw string) (string, error) {
	slashed := strings.ReplaceAll(raw, `\`, "/")
	hasDrive := len(raw) >= 2 && raw[1] == ':' && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z'))
	if raw == "" || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 ||
		filepath.IsAbs(raw) || strings.HasPrefix(slashed, "/") || strings.HasSuffix(slashed, "/") || hasDrive {
		return "", fmt.Errorf("%w: invalid memory path %q", ErrInvalidPath, raw)
	}
	parts := strings.Split(slashed, "/")
	for _, seg := range parts {
		if seg == "" || seg == ".." || strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("%w: segment %q in %q is not allowed", ErrInvalidPath, seg, raw)
		}
	}
	clean := path.Join(parts...)
	if !strings.HasSuffix(clean, ".md") {
		return "", fmt.Errorf("%w: only .md memory files are allowed (%q)", ErrInvalidPath, raw)
	}
	return clean, nil
}

func (s *FileMemoryStore) resolveScopeDir(ctx context.Context, scope MemoryScope, sessionID, projectID string) (string, string, error) {
	if s == nil {
		return "", "", fmt.Errorf("%w: memory store is nil", ErrInvalidConfig)
	}
	if err := ctxOrBG(ctx).Err(); err != nil {
		return "", "", err
	}
	if !scope.IsValid() {
		return "", "", fmt.Errorf("%w: invalid memory scope %q", ErrInvalidInput, scope)
	}
	if scope == ScopeGlobal {
		return filepath.Join(s.rootDir, "global"), "", nil
	}
	pid := strings.TrimSpace(projectID)
	if sid := strings.TrimSpace(sessionID); sid != "" {
		if s.sessionProject == nil {
			return "", "", ErrNoProject
		}
		resolved, err := s.sessionProject(ctxOrBG(ctx), sid)
		if err != nil {
			return "", "", fmt.Errorf("resolve session project: %w", err)
		}
		if resolved = strings.TrimSpace(resolved); resolved == "" {
			return "", "", ErrNoProject
		}
		if pid != "" && pid != resolved {
			return "", "", fmt.Errorf("%w: session %q does not belong to project %q", ErrInvalidInput, sid, pid)
		}
		pid = resolved
	}
	if pid == "" {
		return "", "", ErrNoProject
	}
	if strings.IndexFunc(pid, unicode.IsControl) >= 0 || strings.ContainsAny(pid, " \t\r\n/\\:") || strings.HasPrefix(pid, ".") || strings.Contains(pid, "..") {
		return "", "", fmt.Errorf("%w: invalid project_id %q", ErrInvalidInput, pid)
	}
	return filepath.Join(s.rootDir, "projects", pid), pid, nil
}

type resolvedTarget struct {
	scopeDir, projectID, relPath, uri, absPath string
}

func (s *FileMemoryStore) prepareTarget(ctx context.Context, scope MemoryScope, sessionID, projectID, rawRel string) (resolvedTarget, error) {
	if err := ctxOrBG(ctx).Err(); err != nil {
		return resolvedTarget{}, err
	}
	relPath, err := NormalizeMemoryRelPath(rawRel)
	if err != nil {
		return resolvedTarget{}, err
	}
	scopeDir, pid, err := s.resolveScopeDir(ctx, scope, sessionID, projectID)
	if err != nil {
		return resolvedTarget{}, err
	}
	return resolvedTarget{scopeDir: scopeDir, projectID: pid, relPath: relPath, uri: FormatMemoryURI(scope, relPath), absPath: filepath.Join(scopeDir, filepath.FromSlash(relPath))}, nil
}

// List enumerates all Markdown files in the requested global or project scope in lexicographical order.
func (s *FileMemoryStore) List(ctx context.Context, req ListMemoryRequest) (ListMemoryResult, error) {
	scopeDir, pid, err := s.resolveScopeDir(ctx, req.Scope, req.SessionID, req.ProjectID)
	if err != nil {
		return ListMemoryResult{}, err
	}
	res := ListMemoryResult{Scope: req.Scope, ProjectID: pid, Items: []MemoryEntry{}}
	root, err := os.OpenRoot(scopeDir)
	if errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return ListMemoryResult{}, fmt.Errorf("open memory scope dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	c := ctxOrBG(ctx)
	if err := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := c.Err(); err != nil || rel == "." {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") || d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		unlock := lockMemory(filepath.Join(scopeDir, filepath.FromSlash(rel)), false)
		data, info, rErr := readRegularInRoot(root, rel, s.maxFileBytes, true)
		unlock()
		if rErr != nil {
			if errors.Is(rErr, ErrNotFound) || errors.Is(rErr, ErrInvalidPath) || errors.Is(rErr, ErrInvalidInput) {
				return nil
			}
			return rErr
		}
		res.Items = append(res.Items, MemoryEntry{Scope: req.Scope, ProjectID: pid, RelPath: rel, URI: FormatMemoryURI(req.Scope, rel), Version: ContentVersion(data), SizeBytes: info.Size(), UpdatedAt: info.ModTime().UTC()})
		return nil
	}); err != nil {
		return ListMemoryResult{}, err
	}
	slices.SortFunc(res.Items, func(a, b MemoryEntry) int { return cmp.Compare(a.RelPath, b.RelPath) })
	return res, nil
}

func (s *FileMemoryStore) withLockedTarget(ctx context.Context, scope MemoryScope, sid, pid, rawRel string, writeLock bool, fn func(resolvedTarget, *os.Root) error) error {
	t, err := s.prepareTarget(ctx, scope, sid, pid, rawRel)
	if err != nil {
		return err
	}
	unlock := lockMemory(t.absPath, writeLock)
	defer unlock()
	return withScopeRoot(t.scopeDir, scope, t.relPath, false, func(root *os.Root) error { return fn(t, root) })
}

// Read returns a memory file's content and SHA-256 version under a path-level read lock.
func (s *FileMemoryStore) Read(ctx context.Context, req ReadMemoryRequest) (ReadMemoryResult, error) {
	var res ReadMemoryResult
	err := s.withLockedTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath, false, func(t resolvedTarget, root *os.Root) error {
		data, info, rErr := readRegularInRoot(root, t.relPath, s.maxFileBytes, true)
		if rErr != nil {
			return rErr
		}
		res = ReadMemoryResult{Scope: req.Scope, ProjectID: t.projectID, RelPath: t.relPath, URI: t.uri, Content: string(data), Version: ContentVersion(data), SizeBytes: info.Size(), UpdatedAt: info.ModTime().UTC()}
		return nil
	})
	return res, err
}

func (s *FileMemoryStore) validateContent(content string) error {
	if int64(len(content)) > s.maxFileBytes {
		return fmt.Errorf("%w: content exceeds limit (%d bytes)", ErrInvalidInput, s.maxFileBytes)
	}
	return s.secrets.check(content)
}

// Write atomically creates or overwrites a memory file after secret detection and optimistic lock checks.
func (s *FileMemoryStore) Write(ctx context.Context, req WriteMemoryRequest) (WriteMemoryResult, error) {
	expected := strings.TrimSpace(req.ExpectedVersion)
	if req.CreateOnly && expected != "" {
		return WriteMemoryResult{}, fmt.Errorf("%w: create_only and expected_version cannot both be set", ErrInvalidInput)
	}
	t, err := s.prepareTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath)
	if err != nil {
		return WriteMemoryResult{}, err
	}
	if err := s.validateContent(req.Content); err != nil {
		return WriteMemoryResult{}, err
	}
	unlock := lockMemory(t.absPath, true)
	defer unlock()
	exists, currentBytes, currentVersion := false, []byte(nil), ""
	err = withScopeRoot(t.scopeDir, req.Scope, t.relPath, false, func(root *os.Root) error {
		data, _, rErr := readRegularInRoot(root, t.relPath, s.maxFileBytes, true)
		if errors.Is(rErr, ErrNotFound) {
			return nil
		}
		if rErr == nil {
			exists, currentBytes, currentVersion = true, data, ContentVersion(data)
		}
		return rErr
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		return WriteMemoryResult{}, err
	}
	switch {
	case exists && req.CreateOnly:
		return WriteMemoryResult{}, fmt.Errorf("%w: %s", ErrAlreadyExists, t.uri)
	case exists && (expected == "" || expected != currentVersion):
		return WriteMemoryResult{}, buildConflictError(req.Scope, t.scopeDir, t.relPath, expected, currentVersion, string(currentBytes), req.Content, false, req.SaveConflictDraft)
	case !exists && expected != "":
		return WriteMemoryResult{}, buildConflictError(req.Scope, t.scopeDir, t.relPath, expected, "", "", req.Content, true, req.SaveConflictDraft)
	}
	newBytes := []byte(req.Content)
	if err := withScopeRoot(t.scopeDir, req.Scope, t.relPath, true, func(*os.Root) error { return atomicWriteFile(t.absPath, newBytes) }); err != nil {
		return WriteMemoryResult{}, err
	}
	return WriteMemoryResult{Scope: req.Scope, ProjectID: t.projectID, RelPath: t.relPath, URI: t.uri, Created: !exists, PreviousVersion: currentVersion, Version: ContentVersion(newBytes), BytesWritten: len(newBytes)}, nil
}

// Edit performs an exact text replacement on an existing memory file under path lock and secret detection.
func (s *FileMemoryStore) Edit(ctx context.Context, req EditMemoryRequest) (EditMemoryResult, error) {
	if req.OldText == "" || req.OldText == req.NewText {
		return EditMemoryResult{}, fmt.Errorf("%w: old_text must be non-empty and differ from new_text", ErrInvalidInput)
	}
	if err := s.secrets.check(req.NewText); err != nil {
		return EditMemoryResult{}, err
	}
	expected := strings.TrimSpace(req.ExpectedVersion)
	var res EditMemoryResult
	err := s.withLockedTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath, true, func(t resolvedTarget, root *os.Root) error {
		oldBytes, _, rErr := readRegularInRoot(root, t.relPath, s.maxFileBytes, true)
		if rErr != nil {
			return rErr
		}
		currentVersion, oldContent := ContentVersion(oldBytes), string(oldBytes)
		if expected != "" && expected != currentVersion {
			return &VersionConflictError{Scope: req.Scope, RelPath: t.relPath, ExpectedVersion: expected, CurrentVersion: currentVersion, CurrentContent: oldContent}
		}
		idx := strings.Index(oldContent, req.OldText)
		if idx < 0 {
			return fmt.Errorf("%w: %s", ErrEditTargetNotFound, t.uri)
		}
		newContent, replacements := "", 1
		switch {
		case req.ReplaceAll:
			newContent, replacements = strings.ReplaceAll(oldContent, req.OldText, req.NewText), strings.Count(oldContent, req.OldText)
		case strings.Contains(oldContent[idx+1:], req.OldText):
			return fmt.Errorf("%w: %s", ErrEditTargetAmbiguous, t.uri)
		default:
			newContent = oldContent[:idx] + req.NewText + oldContent[idx+len(req.OldText):]
		}
		if err := s.validateContent(newContent); err != nil {
			return err
		}
		newBytes := []byte(newContent)
		if err := atomicWriteFile(t.absPath, newBytes); err != nil {
			return err
		}
		res = EditMemoryResult{Scope: req.Scope, ProjectID: t.projectID, RelPath: t.relPath, URI: t.uri, PreviousVersion: currentVersion, Version: ContentVersion(newBytes), Replacements: replacements}
		return nil
	})
	return res, err
}

// Delete permanently removes a memory file from disk after verifying ExpectedVersion.
func (s *FileMemoryStore) Delete(ctx context.Context, req DeleteMemoryRequest) error {
	expected := strings.TrimSpace(req.ExpectedVersion)
	if expected == "" {
		return fmt.Errorf("%w: expected_version is required for delete", ErrInvalidInput)
	}
	return s.withLockedTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath, true, func(t resolvedTarget, root *os.Root) error {
		oldBytes, _, rErr := readRegularInRoot(root, t.relPath, s.maxFileBytes, true)
		if rErr != nil {
			return rErr
		}
		if currentVersion := ContentVersion(oldBytes); expected != currentVersion {
			return &VersionConflictError{Scope: req.Scope, RelPath: t.relPath, ExpectedVersion: expected, CurrentVersion: currentVersion, CurrentContent: string(oldBytes)}
		}
		if err := root.Remove(t.relPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete memory %s: %w", t.relPath, err)
		}
		return nil
	})
}

func (s *FileMemoryStore) readBoundedPrefix(ctx context.Context, scope MemoryScope, projectID, relPath string, maxBytes int64) (string, error) {
	var content string
	err := s.withLockedTarget(ctx, scope, "", projectID, relPath, false, func(t resolvedTarget, root *os.Root) error {
		data, _, rErr := readRegularInRoot(root, t.relPath, maxBytes, false)
		content = string(data)
		return rErr
	})
	if errors.Is(err, ErrNoProject) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidPath) {
		return "", nil
	}
	return content, err
}

func withScopeRoot(scopeDir string, scope MemoryScope, relPath string, createParents bool, fn func(*os.Root) error) error {
	if createParents {
		if err := os.MkdirAll(scopeDir, memoryDirPerm); err != nil {
			return fmt.Errorf("create memory scope dir: %w", err)
		}
	}
	root, err := os.OpenRoot(scopeDir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, FormatMemoryURI(scope, relPath))
	}
	if err != nil {
		return fmt.Errorf("open memory scope dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	parts, cur := strings.Split(relPath, "/"), ""
	for i, seg := range parts {
		cur = path.Join(cur, seg)
		isParent := i < len(parts)-1
		info, lErr := root.Lstat(cur)
		switch {
		case lErr == nil:
			if info.Mode()&os.ModeSymlink != 0 || (isParent && !info.IsDir()) {
				return fmt.Errorf("%w: invalid memory path segment %q", ErrInvalidPath, cur)
			}
		case !errors.Is(lErr, os.ErrNotExist):
			return fmt.Errorf("%w: %s: %w", ErrInvalidPath, relPath, lErr)
		case !createParents || !isParent:
			return fn(root)
		default:
			if mErr := root.Mkdir(cur, memoryDirPerm); mErr != nil && !errors.Is(mErr, os.ErrExist) {
				return mErr
			}
		}
	}
	return fn(root)
}

func buildConflictError(scope MemoryScope, scopeDir, relPath, expectedVersion, currentVersion, currentContent, draftContent string, missing, saveDraft bool) error {
	conflictErr := &VersionConflictError{Scope: scope, RelPath: relPath, ExpectedVersion: expectedVersion, CurrentVersion: currentVersion, CurrentContent: currentContent, Missing: missing}
	if !saveDraft {
		return conflictErr
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("generate conflict draft id: %w", err)
	}
	draftRel := path.Join(path.Dir(relPath), fmt.Sprintf("%s.conflict-%s.md", strings.TrimSuffix(path.Base(relPath), ".md"), hex.EncodeToString(raw[:])))
	if err := withScopeRoot(scopeDir, scope, draftRel, true, func(*os.Root) error {
		return atomicWriteFile(filepath.Join(scopeDir, filepath.FromSlash(draftRel)), []byte(draftContent))
	}); err != nil {
		return fmt.Errorf("save conflict draft for %s: %w", relPath, err)
	}
	conflictErr.ConflictDraftPath = draftRel
	return conflictErr
}

func readRegularInRoot(root *os.Root, relPath string, maxBytes int64, strictSize bool) ([]byte, fs.FileInfo, error) {
	info, err := root.Lstat(relPath)
	if err != nil {
		return nil, nil, wrapNotExist(err, relPath)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, relPath)
	}
	if strictSize && info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds size limit (%d bytes)", ErrInvalidInput, relPath, maxBytes)
	}
	f, err := root.Open(relPath)
	if err != nil {
		return nil, nil, wrapNotExist(err, relPath)
	}
	defer func() { _ = f.Close() }()
	limit := maxBytes
	if strictSize {
		limit++
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err == nil && strictSize && int64(len(data)) > maxBytes {
		err = fmt.Errorf("%w: %s exceeds size limit (%d bytes)", ErrInvalidInput, relPath, maxBytes)
	}
	return data, info, err
}

func wrapNotExist(err error, target string) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, target)
	}
	return err
}

func atomicWriteFile(dstPath string, data []byte) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), memoryDirPerm); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".eri-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		err = tmp.Close()
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpPath, dstPath)
}

func lockMemory(key string, write bool) func() {
	memoryLocksMu.Lock()
	entry := memoryLocks[key]
	if entry == nil {
		entry = &pathLockEntry{}
		memoryLocks[key] = entry
	}
	entry.refs++
	memoryLocksMu.Unlock()
	lockFn, unlockFn := entry.mu.RLock, entry.mu.RUnlock
	if write {
		lockFn, unlockFn = entry.mu.Lock, entry.mu.Unlock
	}
	lockFn()
	return func() {
		unlockFn()
		memoryLocksMu.Lock()
		if entry.refs--; entry.refs == 0 && memoryLocks[key] == entry {
			delete(memoryLocks, key)
		}
		memoryLocksMu.Unlock()
	}
}

func ctxOrBG(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
