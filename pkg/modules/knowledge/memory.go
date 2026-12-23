package knowledge

import (
	"bytes"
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
	Lines     int         `json:"lines"`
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
	Lines     int         `json:"lines"`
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
// with content SHA-256 optimistic locking, process-wide path-level RWMutex, and anchored fsync+rename writes.
type FileMemoryStore struct {
	rootDir, lockRoot string
	sessionProject    SessionProjectResolver
	secrets           *secretDetector
	maxFileBytes      int64
}

type pathLockEntry struct {
	mu   sync.RWMutex
	refs int
}

var (
	_             MemoryStore = (*FileMemoryStore)(nil)
	memoryLocksMu sync.Mutex
	memoryLocks   = make(map[string]*pathLockEntry)
)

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
	cleanRoot, maxBytes := filepath.Clean(absRoot), cfg.MaxFileBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxMemoryFileBytes
	}
	return &FileMemoryStore{rootDir: cleanRoot, lockRoot: canonicalLockRoot(cleanRoot), sessionProject: cfg.SessionProject, secrets: newSecretDetector(cfg.KnownSecrets, cfg.KnownSecretsFunc), maxFileBytes: maxBytes}, nil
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
	if raw == "" || !utf8.ValidString(raw) || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.ContainsAny(slashed, ":?#") ||
		filepath.IsAbs(raw) || strings.HasPrefix(slashed, "/") || strings.HasSuffix(slashed, "/") || hasDrive {
		return "", fmt.Errorf("%w: invalid memory path %q", ErrInvalidPath, raw)
	}
	parts := strings.Split(slashed, "/")
	for _, seg := range parts {
		if seg == "" || seg == ".." || strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("%w: segment %q in %q is not allowed", ErrInvalidPath, seg, raw)
		}
	}
	if clean := path.Join(parts...); strings.HasSuffix(clean, ".md") {
		return clean, nil
	}
	return "", fmt.Errorf("%w: only .md memory files are allowed (%q)", ErrInvalidPath, raw)
}

func validateExpectedVersion(raw string) (string, error) {
	if v := strings.TrimSpace(raw); v == "" || (utf8.ValidString(v) && strings.IndexFunc(v, unicode.IsControl) < 0) {
		return v, nil
	}
	return "", fmt.Errorf("%w: invalid expected_version", ErrInvalidInput)
}

func (s *FileMemoryStore) resolveScope(ctx context.Context, scope MemoryScope, sessionID, projectID string) ([]string, string, error) {
	switch {
	case s == nil:
		return nil, "", fmt.Errorf("%w: memory store is nil", ErrInvalidConfig)
	case ctxOrBG(ctx).Err() != nil:
		return nil, "", ctxOrBG(ctx).Err()
	case !scope.IsValid():
		return nil, "", fmt.Errorf("%w: invalid memory scope %q", ErrInvalidInput, scope)
	case scope == ScopeGlobal:
		return []string{"global"}, "", nil
	}
	pid := strings.TrimSpace(projectID)
	if sid := strings.TrimSpace(sessionID); sid != "" {
		if s.sessionProject == nil {
			return nil, "", ErrNoProject
		}
		resolved, err := s.sessionProject(ctxOrBG(ctx), sid)
		if err != nil {
			return nil, "", fmt.Errorf("resolve session project: %w", err)
		}
		if resolved = strings.TrimSpace(resolved); resolved == "" {
			return nil, "", ErrNoProject
		}
		if pid != "" && pid != resolved {
			return nil, "", fmt.Errorf("%w: session %q does not belong to project %q", ErrInvalidInput, sid, pid)
		}
		pid = resolved
	}
	if pid == "" {
		return nil, "", ErrNoProject
	}
	if strings.IndexFunc(pid, unicode.IsControl) >= 0 || strings.ContainsAny(pid, " \t\r\n/\\:?#") || strings.HasPrefix(pid, ".") || strings.Contains(pid, "..") {
		return nil, "", fmt.Errorf("%w: invalid project_id %q", ErrInvalidInput, pid)
	}
	return []string{"projects", pid}, pid, nil
}

type resolvedTarget struct {
	dirSegs                                 []string
	projectID, relPath, baseName, uri, lKey string
}

func (s *FileMemoryStore) prepareTarget(ctx context.Context, scope MemoryScope, sessionID, projectID, rawRel string) (resolvedTarget, error) {
	relPath, err := NormalizeMemoryRelPath(rawRel)
	if err != nil {
		return resolvedTarget{}, err
	}
	segs, pid, err := s.resolveScope(ctx, scope, sessionID, projectID)
	if err != nil {
		return resolvedTarget{}, err
	}
	dirSegs := append([]string(nil), segs...)
	if relParts := strings.Split(relPath, "/"); len(relParts) > 1 {
		dirSegs = append(dirSegs, relParts[:len(relParts)-1]...)
	}
	return resolvedTarget{dirSegs: dirSegs, projectID: pid, relPath: relPath, baseName: path.Base(relPath), uri: FormatMemoryURI(scope, relPath), lKey: filepath.Join(s.lockRoot, strings.ToLower(path.Join(segs...)), strings.ToLower(relPath))}, nil
}

// List enumerates all Markdown files in the requested global or project scope in lexicographical order.
func (s *FileMemoryStore) List(ctx context.Context, req ListMemoryRequest) (ListMemoryResult, error) {
	segs, pid, err := s.resolveScope(ctx, req.Scope, req.SessionID, req.ProjectID)
	if err != nil {
		return ListMemoryResult{}, err
	}
	res := ListMemoryResult{Scope: req.Scope, ProjectID: pid, Items: []MemoryEntry{}}
	root, _, err := openNoSymlinkSubRoot(s.rootDir, segs, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return ListMemoryResult{}, err
	}
	defer func() { _ = root.Close() }()
	c, scopeKey := ctxOrBG(ctx), strings.ToLower(path.Join(segs...))
	if err := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." {
			return walkErr
		}
		if err := c.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") || d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if norm, nErr := NormalizeMemoryRelPath(rel); d.IsDir() || strings.Contains(rel, `\`) || nErr != nil || norm != rel {
			return nil
		}
		unlock := lockMemory(filepath.Join(s.lockRoot, scopeKey, strings.ToLower(rel)), false)
		data, info, rErr := readRegularInRoot(root, rel, s.maxFileBytes, true)
		unlock()
		if rErr != nil {
			if errors.Is(rErr, ErrNotFound) || errors.Is(rErr, ErrInvalidPath) || errors.Is(rErr, ErrInvalidInput) {
				return nil
			}
			return rErr
		}
		res.Items = append(res.Items, MemoryEntry{Scope: req.Scope, ProjectID: pid, RelPath: rel, URI: FormatMemoryURI(req.Scope, rel), Version: ContentVersion(data), SizeBytes: info.Size(), Lines: countMemoryLines(data), UpdatedAt: info.ModTime().UTC()})
		return nil
	}); err != nil {
		return ListMemoryResult{}, err
	}
	slices.SortFunc(res.Items, func(a, b MemoryEntry) int { return cmp.Compare(a.RelPath, b.RelPath) })
	return res, nil
}

func countMemoryLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func (s *FileMemoryStore) withLockedTarget(ctx context.Context, scope MemoryScope, sid, pid, rawRel string, writeLock bool, fn func(resolvedTarget, *os.Root, string) error) error {
	t, err := s.prepareTarget(ctx, scope, sid, pid, rawRel)
	if err != nil {
		return err
	}
	unlock := lockMemory(t.lKey, writeLock)
	defer unlock()
	dirRoot, dirPath, err := openNoSymlinkSubRoot(s.rootDir, t.dirSegs, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, t.uri)
		}
		return err
	}
	defer func() { _ = dirRoot.Close() }()
	return fn(t, dirRoot, dirPath)
}

// Read returns a memory file's content and SHA-256 version under a path-level read lock.
func (s *FileMemoryStore) Read(ctx context.Context, req ReadMemoryRequest) (ReadMemoryResult, error) {
	var res ReadMemoryResult
	err := s.withLockedTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath, false, func(t resolvedTarget, dirRoot *os.Root, _ string) error {
		data, info, rErr := readRegularInRoot(dirRoot, t.baseName, s.maxFileBytes, true)
		if rErr == nil {
			res = ReadMemoryResult{Scope: req.Scope, ProjectID: t.projectID, RelPath: t.relPath, URI: t.uri, Content: string(data), Version: ContentVersion(data), SizeBytes: info.Size(), Lines: countMemoryLines(data), UpdatedAt: info.ModTime().UTC()}
		}
		return rErr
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
	expected, err := validateExpectedVersion(req.ExpectedVersion)
	if err != nil {
		return WriteMemoryResult{}, err
	}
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
	unlock := lockMemory(t.lKey, true)
	defer unlock()
	exists, currentBytes, currentVersion := false, []byte(nil), ""
	dirRoot, dirPath, oErr := openNoSymlinkSubRoot(s.rootDir, t.dirSegs, false)
	if oErr == nil {
		defer func() { _ = dirRoot.Close() }()
		if data, _, rErr := readRegularInRoot(dirRoot, t.baseName, s.maxFileBytes, true); rErr == nil {
			exists, currentBytes, currentVersion = true, data, ContentVersion(data)
		} else if !errors.Is(rErr, ErrNotFound) {
			return WriteMemoryResult{}, rErr
		}
	} else if !errors.Is(oErr, os.ErrNotExist) {
		return WriteMemoryResult{}, oErr
	}
	switch {
	case exists && req.CreateOnly:
		return WriteMemoryResult{}, fmt.Errorf("%w: %s", ErrAlreadyExists, t.uri)
	case exists && (expected == "" || expected != currentVersion):
		return WriteMemoryResult{}, s.buildConflictError(req.Scope, t, expected, currentVersion, string(currentBytes), req.Content, false, req.SaveConflictDraft)
	case !exists && expected != "":
		return WriteMemoryResult{}, s.buildConflictError(req.Scope, t, expected, "", "", req.Content, true, req.SaveConflictDraft)
	}
	if dirRoot == nil {
		if dirRoot, dirPath, err = openNoSymlinkSubRoot(s.rootDir, t.dirSegs, true); err != nil {
			return WriteMemoryResult{}, err
		}
		defer func() { _ = dirRoot.Close() }()
	}
	if info, lErr := dirRoot.Lstat(t.baseName); lErr == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		return WriteMemoryResult{}, fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, t.relPath)
	}
	newBytes := []byte(req.Content)
	if err := atomicWriteInDirRoot(dirRoot, dirPath, t.baseName, newBytes); err != nil {
		return WriteMemoryResult{}, err
	}
	return WriteMemoryResult{Scope: req.Scope, ProjectID: t.projectID, RelPath: t.relPath, URI: t.uri, Created: !exists, PreviousVersion: currentVersion, Version: ContentVersion(newBytes), BytesWritten: len(newBytes)}, nil
}

func (s *FileMemoryStore) readCheckedVersion(dirRoot *os.Root, scope MemoryScope, t resolvedTarget, expected string) (string, string, error) {
	oldBytes, _, err := readRegularInRoot(dirRoot, t.baseName, s.maxFileBytes, true)
	if err != nil {
		return "", "", err
	}
	ver, content := ContentVersion(oldBytes), string(oldBytes)
	if expected != "" && expected != ver {
		return "", "", &VersionConflictError{Scope: scope, RelPath: t.relPath, ExpectedVersion: expected, CurrentVersion: ver, CurrentContent: content}
	}
	return ver, content, nil
}

// Edit performs an exact text replacement on an existing memory file under path lock and secret detection.
func (s *FileMemoryStore) Edit(ctx context.Context, req EditMemoryRequest) (EditMemoryResult, error) {
	expected, err := validateExpectedVersion(req.ExpectedVersion)
	switch {
	case req.OldText == "" || req.OldText == req.NewText:
		return EditMemoryResult{}, fmt.Errorf("%w: old_text must be non-empty and differ from new_text", ErrInvalidInput)
	case err != nil:
		return EditMemoryResult{}, err
	case req.ReplaceAll && expected == "":
		return EditMemoryResult{}, fmt.Errorf("%w: replace_all requires expected_version", ErrInvalidInput)
	case s.secrets.check(req.NewText) != nil:
		return EditMemoryResult{}, s.secrets.check(req.NewText)
	}
	var res EditMemoryResult
	err = s.withLockedTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath, true, func(t resolvedTarget, dirRoot *os.Root, dirPath string) error {
		currentVersion, oldContent, rErr := s.readCheckedVersion(dirRoot, req.Scope, t, expected)
		if rErr != nil {
			return rErr
		}
		idx := strings.Index(oldContent, req.OldText)
		if idx < 0 {
			return fmt.Errorf("%w: %s", ErrEditTargetNotFound, t.uri)
		}
		replacements, diff := 1, int64(len(req.NewText))-int64(len(req.OldText))
		if req.ReplaceAll {
			replacements = strings.Count(oldContent, req.OldText)
		} else if strings.Contains(oldContent[idx+1:], req.OldText) {
			return fmt.Errorf("%w: %s", ErrEditTargetAmbiguous, t.uri)
		}
		if diff > 0 && int64(replacements) > (s.maxFileBytes-int64(len(oldContent)))/diff {
			return fmt.Errorf("%w: content exceeds limit (%d bytes)", ErrInvalidInput, s.maxFileBytes)
		}
		newContent := oldContent[:idx] + req.NewText + oldContent[idx+len(req.OldText):]
		if req.ReplaceAll {
			newContent = strings.ReplaceAll(oldContent, req.OldText, req.NewText)
		}
		if err := s.validateContent(newContent); err != nil {
			return err
		}
		newBytes := []byte(newContent)
		if err := atomicWriteInDirRoot(dirRoot, dirPath, t.baseName, newBytes); err != nil {
			return err
		}
		res = EditMemoryResult{Scope: req.Scope, ProjectID: t.projectID, RelPath: t.relPath, URI: t.uri, PreviousVersion: currentVersion, Version: ContentVersion(newBytes), Replacements: replacements}
		return nil
	})
	return res, err
}

// Delete permanently removes a memory file from disk after verifying ExpectedVersion.
func (s *FileMemoryStore) Delete(ctx context.Context, req DeleteMemoryRequest) error {
	expected, err := validateExpectedVersion(req.ExpectedVersion)
	if err != nil || expected == "" {
		if err == nil {
			err = fmt.Errorf("%w: expected_version is required for delete", ErrInvalidInput)
		}
		return err
	}
	return s.withLockedTarget(ctx, req.Scope, req.SessionID, req.ProjectID, req.RelPath, true, func(t resolvedTarget, dirRoot *os.Root, _ string) error {
		if _, _, err := s.readCheckedVersion(dirRoot, req.Scope, t, expected); err != nil {
			return err
		}
		if err := dirRoot.Remove(t.baseName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete memory %s: %w", t.relPath, err)
		}
		return nil
	})
}

func (s *FileMemoryStore) readBoundedPrefix(ctx context.Context, scope MemoryScope, projectID, relPath string, maxBytes int64) (string, error) {
	var content string
	err := s.withLockedTarget(ctx, scope, "", projectID, relPath, false, func(t resolvedTarget, dirRoot *os.Root, _ string) error {
		data, _, rErr := readRegularInRoot(dirRoot, t.baseName, maxBytes, false)
		content = string(data)
		return rErr
	})
	if cErr := ctxOrBG(ctx).Err(); cErr != nil {
		return "", cErr
	}
	if errors.Is(err, ErrNoProject) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidPath) || errors.Is(err, os.ErrPermission) {
		return "", nil
	}
	return content, err
}

func openNoSymlinkSubRoot(baseDir string, subSegs []string, create bool) (resRoot *os.Root, resDir string, retErr error) {
	if info, err := os.Lstat(baseDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, "", fmt.Errorf("%w: root %q is not a regular directory", ErrInvalidPath, baseDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) || !create {
		return nil, "", err
	} else if err := os.MkdirAll(baseDir, memoryDirPerm); err != nil {
		return nil, "", err
	}
	cur, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if retErr != nil && cur != nil {
			_ = cur.Close()
		}
	}()
	curDir := baseDir
	for _, seg := range subSegs {
		info, lErr := cur.Lstat(seg)
		if errors.Is(lErr, os.ErrNotExist) && create {
			if mErr := cur.Mkdir(seg, memoryDirPerm); mErr != nil && !errors.Is(mErr, os.ErrExist) {
				return nil, "", mErr
			}
			info, lErr = cur.Lstat(seg)
		}
		if lErr != nil {
			return nil, "", lErr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, "", fmt.Errorf("%w: directory segment %q is symlink or non-directory", ErrInvalidPath, seg)
		}
		next, oErr := cur.OpenRoot(seg)
		if oErr != nil {
			return nil, "", oErr
		}
		_ = cur.Close()
		cur, curDir = next, filepath.Join(curDir, seg)
	}
	return cur, curDir, nil
}

func canonicalLockRoot(absRoot string) string {
	for cur, tail := absRoot, []string(nil); ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return absRoot
		}
		tail, cur = append(tail, filepath.Base(cur)), parent
	}
}

func createTempWithRetry(openFn func(name string) (*os.File, bool, error)) (*os.File, string, error) {
	for range 32 {
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, "", err
		}
		cand := ".eri-tmp-" + hex.EncodeToString(raw[:])
		f, exists, err := openFn(cand)
		if err == nil {
			return f, cand, nil
		}
		if !exists {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("create temp: exhausted attempts")
}

func writeSyncClose(tmp *os.File, data []byte) error {
	_, err := tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cErr := tmp.Close(); err == nil {
		err = cErr
	}
	return err
}

func (s *FileMemoryStore) buildConflictError(scope MemoryScope, t resolvedTarget, expectedVersion, currentVersion, currentContent, draftContent string, missing, saveDraft bool) error {
	conflictErr := &VersionConflictError{Scope: scope, RelPath: t.relPath, ExpectedVersion: expectedVersion, CurrentVersion: currentVersion, CurrentContent: currentContent, Missing: missing}
	if !saveDraft {
		return conflictErr
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	draftBase := fmt.Sprintf("%s.conflict-%s.md", strings.TrimSuffix(t.baseName, ".md"), hex.EncodeToString(raw[:]))
	dirRoot, dirPath, err := openNoSymlinkSubRoot(s.rootDir, t.dirSegs, true)
	if err != nil {
		return fmt.Errorf("save conflict draft for %s: %w", t.relPath, err)
	}
	defer func() { _ = dirRoot.Close() }()
	if err := atomicWriteInDirRoot(dirRoot, dirPath, draftBase, []byte(draftContent)); err != nil {
		return fmt.Errorf("save conflict draft for %s: %w", t.relPath, err)
	}
	conflictErr.ConflictDraftPath = path.Join(path.Dir(t.relPath), draftBase)
	return conflictErr
}

func readRegularInRoot(root *os.Root, relPath string, maxBytes int64, strictSize bool) (data []byte, info fs.FileInfo, err error) {
	defer func() {
		if errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("%w: %s", ErrNotFound, relPath)
		}
	}()
	if info, err = root.Lstat(relPath); err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, relPath)
	}
	if strictSize && info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds size limit (%d bytes)", ErrInvalidInput, relPath, maxBytes)
	}
	f, err := root.Open(relPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	limit := maxBytes
	if strictSize {
		limit++
	}
	if data, err = io.ReadAll(io.LimitReader(f, limit)); err == nil && strictSize && int64(len(data)) > maxBytes {
		err = fmt.Errorf("%w: %s exceeds size limit (%d bytes)", ErrInvalidInput, relPath, maxBytes)
	}
	return data, info, err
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
