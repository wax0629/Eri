package workspace

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

const (
	wtDirPerm              os.FileMode = 0o750
	wtMaxSlugLen                       = 48
	wtMaxBranchGenAttempts             = 8
	wtRollbackTimeout                  = 10 * time.Second
)

// CreateWorktreeRequest configures creation of a managed Git worktree for a session.
type CreateWorktreeRequest struct {
	SessionID string `json:"session_id"`
	Branch    string `json:"branch,omitempty"`
	BaseRef   string `json:"base_ref,omitempty"`
}

// WorktreeInfo describes a newly created managed Git worktree bound to a session.
type WorktreeInfo struct {
	SessionID string  `json:"session_id"`
	ProjectID string  `json:"project_id"`
	RepoRoot  string  `json:"repo_root"`
	Path      string  `json:"path"`
	Branch    string  `json:"branch"`
	BaseRef   string  `json:"base_ref,omitempty"`
	HeadSHA   string  `json:"head_sha,omitempty"`
	Binding   Binding `json:"binding"`
}

// RemoveWorktreeRequest configures removal of a session's managed Git worktree.
type RemoveWorktreeRequest struct {
	SessionID string `json:"session_id"`
	Force     bool   `json:"force"`
}

type wtLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	wtSharedLocksMu sync.Mutex
	wtSharedLocks   = make(map[string]*wtLockEntry)
)

type wtSessionCtx struct {
	projectID    string
	hasDedicated bool
	dedicated    Binding
}

// CreateSessionWorktree creates a managed Git worktree under <worktreesRoot>/<session_id>/<slug>
// from the session's bound project Git repository and atomically binds it as the session's
// dedicated workspace directory. If persisting the session binding fails, the created worktree
// and newly created branch are rolled back immediately.
func (s *GitService) CreateSessionWorktree(ctx context.Context, req CreateWorktreeRequest) (WorktreeInfo, error) {
	if err := s.gitRequireReady(); err != nil {
		return WorktreeInfo{}, err
	}
	if s.worktreesRoot == "" {
		return WorktreeInfo{}, fmt.Errorf("%w: worktrees root is not configured", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return WorktreeInfo{}, err
	}
	if err := validateEntityID("session_id", req.SessionID); err != nil {
		return WorktreeInfo{}, err
	}
	if err := wtValidateSessionSegment(req.SessionID); err != nil {
		return WorktreeInfo{}, err
	}

	rawBaseRef := strings.TrimSpace(req.BaseRef)
	if rawBaseRef != "" {
		if err := wtValidateRefInput("base_ref", rawBaseRef); err != nil {
			return WorktreeInfo{}, err
		}
	}

	rawBranch := strings.TrimSpace(req.Branch)
	if rawBranch != "" {
		if err := wtValidateRefInput("branch", rawBranch); err != nil {
			return WorktreeInfo{}, err
		}
	}

	unlock := wtLockSession(s.worktreesRoot, req.SessionID)
	defer unlock()

	sessCtx, err := wtLookupSessionContext(c, s.wsMgr.store, req.SessionID)
	if err != nil {
		return WorktreeInfo{}, err
	}
	if sessCtx.hasDedicated {
		return WorktreeInfo{}, fmt.Errorf("%w: session %s", ErrSessionHasDedicatedWorkspace, req.SessionID)
	}
	if sessCtx.projectID == "" {
		return WorktreeInfo{}, fmt.Errorf("%w: session %s is not associated with a project", ErrWorkspaceUnbound, req.SessionID)
	}

	projWS, err := s.wsMgr.ResolveProjectWorkspace(c, sessCtx.projectID)
	if err != nil {
		return WorktreeInfo{}, err
	}

	meta, err := s.gitInspectRepoMeta(c, projWS.RootPath, false)
	if err != nil {
		return WorktreeInfo{}, err
	}
	if !meta.isGitRepo {
		return WorktreeInfo{}, fmt.Errorf("%w: %s", ErrNotGitRepo, projWS.RootPath)
	}

	baseRefDisplay, baseSHA, err := s.wtResolveBaseCommit(c, meta.repoRoot, rawBaseRef)
	if err != nil {
		return WorktreeInfo{}, err
	}

	sessionRoot := filepath.Join(s.worktreesRoot, req.SessionID)
	branch, wtPath, err := s.wtAllocateBranchAndPath(c, meta.repoRoot, sessionRoot, req.SessionID, rawBranch)
	if err != nil {
		return WorktreeInfo{}, err
	}

	if err := os.MkdirAll(sessionRoot, wtDirPerm); err != nil {
		return WorktreeInfo{}, fmt.Errorf("create worktree session directory %s: %w", sessionRoot, err)
	}
	if !wtIsStrictSubpath(gitCanonicalPath(sessionRoot), gitCanonicalPath(wtPath)) {
		wtCleanupEmptySessionDir(sessionRoot)
		return WorktreeInfo{}, fmt.Errorf("%w: worktree path %q escapes managed session root", ErrPathEscape, wtPath)
	}

	addRes, err := s.gitRun(c, meta.repoRoot, gitMetadataMaxStdoutBytes, "worktree", "add", "-b", branch, "--", wtPath, baseSHA)
	if err != nil {
		wtCleanupEmptySessionDir(sessionRoot)
		return WorktreeInfo{}, err
	}
	if addRes.exitCode != 0 {
		wtCleanupEmptySessionDir(sessionRoot)
		if wtIsAlreadyExistsErr(addRes.stderr) {
			return WorktreeInfo{}, fmt.Errorf("%w: %s", ErrWorktreeExists, strings.TrimSpace(addRes.stderr))
		}
		return WorktreeInfo{}, fmt.Errorf("git worktree add failed (exit %d): %s", addRes.exitCode, strings.TrimSpace(addRes.stderr))
	}

	binding, bindErr := wtBindSessionDirIfAbsent(c, s.wsMgr.store, req.SessionID, wtPath)
	if bindErr != nil {
		s.wtRollbackCreate(meta.repoRoot, wtPath, branch, sessionRoot)
		return WorktreeInfo{}, bindErr
	}

	return WorktreeInfo{
		SessionID: req.SessionID,
		ProjectID: sessCtx.projectID,
		RepoRoot:  meta.repoRoot,
		Path:      binding.RootPath,
		Branch:    branch,
		BaseRef:   baseRefDisplay,
		HeadSHA:   baseSHA,
		Binding:   binding,
	}, nil
}

// RemoveSessionWorktree removes a session's managed Git worktree under
// <worktreesRoot>/<session_id>/ and unbinds the session's dedicated directory.
//
// Directories outside the session's managed worktrees root (or non-worktree directories) are
// rejected with ErrWorktreeNotManaged and never deleted. Dirty worktrees require Force=true or
// return ErrWorktreeDirty. If the managed directory was already deleted externally, git worktree
// prune is executed on the project's repository (when reachable) before unbinding the session.
func (s *GitService) RemoveSessionWorktree(ctx context.Context, req RemoveWorktreeRequest) error {
	if err := s.gitRequireReady(); err != nil {
		return err
	}
	if s.worktreesRoot == "" {
		return fmt.Errorf("%w: worktrees root is not configured", ErrInvalidConfig)
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return err
	}
	if err := validateEntityID("session_id", req.SessionID); err != nil {
		return err
	}
	if err := wtValidateSessionSegment(req.SessionID); err != nil {
		return err
	}

	unlock := wtLockSession(s.worktreesRoot, req.SessionID)
	defer unlock()

	sessCtx, err := wtLookupSessionContext(c, s.wsMgr.store, req.SessionID)
	if err != nil {
		return err
	}
	if !sessCtx.hasDedicated {
		return fmt.Errorf("%w: session %s has no dedicated workspace", ErrWorktreeNotManaged, req.SessionID)
	}

	sessionRoot := filepath.Join(s.worktreesRoot, req.SessionID)
	canonSessionRoot := gitCanonicalPath(sessionRoot)
	wtPath := sessCtx.dedicated.RootPath
	canonWTPath := gitCanonicalPath(wtPath)
	if !wtIsStrictSubpath(canonSessionRoot, canonWTPath) {
		return fmt.Errorf("%w: %s is outside managed worktree root", ErrWorktreeNotManaged, wtPath)
	}

	linfo, statErr := os.Lstat(wtPath)
	switch {
	case statErr == nil:
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
			return fmt.Errorf("%w: %s is not a managed worktree directory", ErrWorktreeNotManaged, wtPath)
		}
		meta, metaErr := s.gitInspectRepoMeta(c, wtPath, false)
		if metaErr != nil {
			return metaErr
		}
		if !meta.isGitRepo || !meta.isWorktree {
			return fmt.Errorf("%w: %s is not a linked git worktree", ErrWorktreeNotManaged, wtPath)
		}

		if !req.Force {
			dirty, dirtyErr := s.wtIsWorktreeDirty(c, wtPath)
			if dirtyErr != nil {
				return dirtyErr
			}
			if dirty {
				return fmt.Errorf("%w: %s", ErrWorktreeDirty, wtPath)
			}
		}

		mainRepoDir, repoErr := s.wtFindMainRepoDir(c, wtPath, meta)
		if repoErr != nil {
			return repoErr
		}
		rmArgs := []string{"worktree", "remove"}
		if req.Force {
			rmArgs = append(rmArgs, "--force")
		}
		rmArgs = append(rmArgs, "--", wtPath)
		rmRes, runErr := s.gitRun(c, mainRepoDir, gitMetadataMaxStdoutBytes, rmArgs...)
		if runErr != nil {
			return runErr
		}
		if rmRes.exitCode != 0 {
			if !req.Force && wtIsDirtyRemoveErr(rmRes.stderr) {
				return fmt.Errorf("%w: %s", ErrWorktreeDirty, wtPath)
			}
			return fmt.Errorf("git worktree remove failed (exit %d): %s", rmRes.exitCode, strings.TrimSpace(rmRes.stderr))
		}

	case errors.Is(statErr, os.ErrNotExist):
		// Managed worktree was already deleted externally: prune stale git metadata and unbind.
		s.wtTryPruneProjectRepo(c, sessCtx.projectID)

	default:
		return fmt.Errorf("stat worktree %s: %w", wtPath, statErr)
	}

	if err := wtUnbindSessionDirMatching(c, s.wsMgr.store, req.SessionID, wtPath); err != nil {
		return err
	}
	wtCleanupEmptySessionDir(sessionRoot)
	return nil
}

func (s *GitService) wtAllocateBranchAndPath(
	ctx context.Context,
	repoRoot, sessionRoot, sessionID, rawBranch string,
) (branch, wtPath string, err error) {
	if rawBranch != "" {
		if err := s.wtValidateBranchName(ctx, repoRoot, rawBranch); err != nil {
			return "", "", err
		}
		exists, err := s.wtBranchExists(ctx, repoRoot, rawBranch)
		if err != nil {
			return "", "", err
		}
		if exists {
			return "", "", fmt.Errorf("%w: branch %q already exists", ErrWorktreeExists, rawBranch)
		}
		slug := wtSafeSlug(rawBranch)
		candidate := filepath.Join(sessionRoot, slug)
		if !wtIsStrictSubpath(gitCanonicalPath(sessionRoot), gitCanonicalPath(candidate)) {
			return "", "", fmt.Errorf("%w: worktree slug %q escapes managed root", ErrPathEscape, slug)
		}
		if _, statErr := os.Lstat(candidate); statErr == nil {
			return "", "", fmt.Errorf("%w: directory %s already exists", ErrWorktreeExists, candidate)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", "", fmt.Errorf("stat worktree candidate %s: %w", candidate, statErr)
		}
		return rawBranch, candidate, nil
	}

	for attempt := 0; attempt < wtMaxBranchGenAttempts; attempt++ {
		genBranch, slug, genErr := wtGenerateBranch(sessionID)
		if genErr != nil {
			return "", "", genErr
		}
		exists, existErr := s.wtBranchExists(ctx, repoRoot, genBranch)
		if existErr != nil {
			return "", "", existErr
		}
		if exists {
			continue
		}
		candidate := filepath.Join(sessionRoot, slug)
		if !wtIsStrictSubpath(gitCanonicalPath(sessionRoot), gitCanonicalPath(candidate)) {
			return "", "", fmt.Errorf("%w: generated worktree path escapes managed root", ErrPathEscape)
		}
		if _, statErr := os.Lstat(candidate); errors.Is(statErr, os.ErrNotExist) {
			return genBranch, candidate, nil
		}
	}
	return "", "", fmt.Errorf("%w: failed to allocate unique worktree branch and directory", ErrWorktreeExists)
}

func (s *GitService) wtResolveBaseCommit(ctx context.Context, repoRoot, rawBaseRef string) (displayRef, sha string, err error) {
	targetRef := rawBaseRef
	if targetRef == "" {
		targetRef = "HEAD"
	}
	res, err := s.gitRun(ctx, repoRoot, 1024, "rev-parse", "--verify", "--quiet", targetRef+"^{commit}")
	if err != nil {
		return "", "", err
	}
	if res.exitCode != 0 {
		if rawBaseRef == "" {
			return "", "", fmt.Errorf("%w: repository has no valid commits", ErrNotGitRepo)
		}
		return "", "", fmt.Errorf("%w: base_ref %q does not resolve to a commit", ErrInvalidInput, rawBaseRef)
	}
	commitSHA := strings.TrimSpace(string(res.stdout))
	if commitSHA == "" {
		if rawBaseRef == "" {
			return "", "", fmt.Errorf("%w: repository has no valid commits", ErrNotGitRepo)
		}
		return "", "", fmt.Errorf("%w: base_ref %q resolved to empty commit SHA", ErrInvalidInput, rawBaseRef)
	}
	return targetRef, commitSHA, nil
}

func (s *GitService) wtValidateBranchName(ctx context.Context, repoRoot, branch string) error {
	if branch == "" || branch == "HEAD" || branch == "@" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidInput, branch)
	}
	if strings.ContainsAny(branch, " \t\r\n\x00\\") || strings.Contains(branch, "..") {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidInput, branch)
	}
	res, err := s.gitRun(ctx, repoRoot, 1024, "check-ref-format", "--branch", branch)
	if err != nil {
		return err
	}
	if res.exitCode != 0 {
		return fmt.Errorf("%w: invalid git branch name %q", ErrInvalidInput, branch)
	}
	return nil
}

func (s *GitService) wtBranchExists(ctx context.Context, repoRoot, branch string) (bool, error) {
	res, err := s.gitRun(ctx, repoRoot, 1024, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	return res.exitCode == 0, nil
}

func (s *GitService) wtRollbackCreate(repoRoot, wtPath, branch, sessionRoot string) {
	rbCtx, cancel := context.WithTimeout(context.Background(), wtRollbackTimeout)
	defer cancel()

	rmRes, err := s.gitRun(rbCtx, repoRoot, gitMetadataMaxStdoutBytes, "worktree", "remove", "--force", "--", wtPath)
	if err != nil || rmRes.exitCode != 0 {
		if wtIsStrictSubpath(gitCanonicalPath(sessionRoot), gitCanonicalPath(wtPath)) {
			_ = os.RemoveAll(wtPath)
		}
		_, _ = s.gitRun(rbCtx, repoRoot, gitMetadataMaxStdoutBytes, "worktree", "prune")
	}
	_, _ = s.gitRun(rbCtx, repoRoot, gitMetadataMaxStdoutBytes, "branch", "-D", "--", branch)
	wtCleanupEmptySessionDir(sessionRoot)
}

func (s *GitService) wtFindMainRepoDir(ctx context.Context, wtPath string, meta gitRepoMeta) (string, error) {
	res, err := s.gitRun(ctx, wtPath, gitMetadataMaxStdoutBytes, "worktree", "list", "--porcelain")
	if err == nil && res.exitCode == 0 {
		for _, line := range strings.Split(string(res.stdout), "\n") {
			trimmedLine := strings.TrimSuffix(line, "\r")
			if strings.HasPrefix(trimmedLine, "worktree ") {
				candidate := strings.TrimPrefix(trimmedLine, "worktree ")
				if candidate != "" {
					return gitCanonicalPath(candidate), nil
				}
			}
		}
	}
	if meta.gitCommonDir != "" {
		parent := filepath.Dir(meta.gitCommonDir)
		if info, statErr := os.Stat(parent); statErr == nil && info.IsDir() {
			return parent, nil
		}
	}
	return "", fmt.Errorf("%w: unable to locate main git repository for worktree %s", ErrNotGitRepo, wtPath)
}

func (s *GitService) wtIsWorktreeDirty(ctx context.Context, wtPath string) (bool, error) {
	res, err := s.gitRun(ctx, wtPath, gitMetadataMaxStdoutBytes, "status", "--porcelain=v2", "-z", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	if res.exitCode != 0 {
		return false, fmt.Errorf("git status failed for worktree %s (exit %d): %s", wtPath, res.exitCode, strings.TrimSpace(res.stderr))
	}
	if res.truncated {
		return true, nil
	}
	parsed := gitParseStatus(res.stdout, "")
	return len(parsed.items) > 0, nil
}

func (s *GitService) wtTryPruneProjectRepo(ctx context.Context, projectID string) {
	if projectID == "" {
		return
	}
	projBinding, err := s.wsMgr.GetProjectBinding(ctx, projectID)
	if err != nil {
		return
	}
	meta, err := s.gitInspectRepoMeta(ctx, projBinding.RootPath, false)
	if err != nil || !meta.isGitRepo {
		return
	}
	_, _ = s.gitRun(ctx, meta.repoRoot, gitMetadataMaxStdoutBytes, "worktree", "prune")
}

func wtLookupSessionContext(ctx context.Context, st *store.Store, sessionID string) (wtSessionCtx, error) {
	var out wtSessionCtx
	err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		projID, exists, err := lookupSessionProjectIDTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: session %s", store.ErrNotFound, sessionID)
		}
		out.projectID = projID
		sessBinding, found, err := queryBindingTx(ctx, tx, ScopeSession, sessionID)
		if err != nil {
			return err
		}
		out.hasDedicated = found
		out.dedicated = sessBinding
		return nil
	})
	if err != nil {
		return wtSessionCtx{}, err
	}
	return out, nil
}

func wtValidateSessionSegment(sessionID string) error {
	if sessionID == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\:`) {
		return fmt.Errorf("%w: session_id %q is not a safe directory segment", ErrInvalidInput, sessionID)
	}
	return nil
}

func wtBindSessionDirIfAbsent(ctx context.Context, st *store.Store, sessionID, rootPath string) (Binding, error) {
	if err := validateScopeID(ScopeSession, sessionID); err != nil {
		return Binding{}, err
	}
	cleanRoot, err := validateRootDirPath(rootPath)
	if err != nil {
		return Binding{}, err
	}
	c := ctxOrBG(ctx)
	var result Binding
	err = st.WithTx(c, func(tx *sql.Tx) error {
		if err := ensureScopeEntityExistsTx(c, tx, ScopeSession, sessionID); err != nil {
			return err
		}
		_, found, err := queryBindingTx(c, tx, ScopeSession, sessionID)
		if err != nil {
			return err
		}
		if found {
			return fmt.Errorf("%w: session %s", ErrSessionHasDedicatedWorkspace, sessionID)
		}
		now := time.Now().UTC()
		sessID := sql.NullString{String: sessionID, Valid: true}
		const insertSQL = `
			INSERT INTO local_dir_bindings (
				scope_type, scope_id, project_id, session_id, root_path, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)`
		if _, err := tx.ExecContext(c, insertSQL,
			string(ScopeSession), sessionID, sql.NullString{}, sessID, cleanRoot,
			formatTime(now), formatTime(now),
		); err != nil {
			return fmt.Errorf("insert session worktree binding (%s): %w", sessionID, err)
		}
		result = Binding{
			Scope:     ScopeSession,
			ScopeID:   sessionID,
			SessionID: sessionID,
			RootPath:  cleanRoot,
			CreatedAt: now,
			UpdatedAt: now,
		}
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return result.Clone(), nil
}

func wtUnbindSessionDirMatching(ctx context.Context, st *store.Store, sessionID, expectedRootPath string) error {
	if err := validateScopeID(ScopeSession, sessionID); err != nil {
		return err
	}
	c := ctxOrBG(ctx)
	return st.WithTx(c, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			c,
			`DELETE FROM local_dir_bindings WHERE scope_type = ? AND scope_id = ? AND root_path = ?`,
			string(ScopeSession), sessionID, expectedRootPath,
		); err != nil {
			return fmt.Errorf("delete session worktree binding (%s): %w", sessionID, err)
		}
		return nil
	})
}

func wtValidateRefInput(field, raw string) error {
	if strings.ContainsAny(raw, " \t\r\n\x00") || strings.HasPrefix(raw, "-") {
		return fmt.Errorf("%w: invalid %s %q", ErrInvalidInput, field, raw)
	}
	return nil
}

func wtGenerateBranch(sessionID string) (branch, slug string, err error) {
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", "", fmt.Errorf("generate worktree suffix: %w", err)
	}
	suffix := hex.EncodeToString(rnd[:])
	shortSess := wtShortSessionSlug(sessionID)
	slug = shortSess + "-" + suffix
	branch = "eri/" + slug
	return branch, slug, nil
}

func wtShortSessionSlug(sessionID string) string {
	var b strings.Builder
	for i := 0; i < len(sessionID) && b.Len() < 12; i++ {
		c := sessionID[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "sess"
	}
	return b.String()
}

func wtSafeSlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw) && b.Len() < wtMaxSlugLen; i++ {
		c := raw[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-.")
	if slug == "" || slug == "." || slug == ".." {
		return "wt"
	}
	return slug
}

func wtIsStrictSubpath(baseDir, targetPath string) bool {
	base := filepath.Clean(baseDir)
	target := filepath.Clean(targetPath)
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." || rel == ".." {
		return false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func wtCleanupEmptySessionDir(sessionRoot string) {
	// os.Remove only removes an empty directory and safely fails if sibling entries exist.
	_ = os.Remove(sessionRoot)
}

func wtIsAlreadyExistsErr(stderr string) bool {
	msg := strings.ToLower(stderr)
	return strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "already checked out") ||
		strings.Contains(msg, "already used by worktree") ||
		strings.Contains(msg, "already registered")
}

func wtIsDirtyRemoveErr(stderr string) bool {
	msg := strings.ToLower(stderr)
	return strings.Contains(msg, "contains modified or untracked files") ||
		strings.Contains(msg, "use --force")
}

func wtLockSession(worktreesRoot, sessionID string) func() {
	key := gitCanonicalPath(worktreesRoot) + "\x00" + sessionID
	entry := wtAcquireLock(key)
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		wtReleaseLock(key, entry)
	}
}

func wtAcquireLock(key string) *wtLockEntry {
	wtSharedLocksMu.Lock()
	defer wtSharedLocksMu.Unlock()
	entry, ok := wtSharedLocks[key]
	if !ok {
		entry = &wtLockEntry{}
		wtSharedLocks[key] = entry
	}
	entry.refs++
	return entry
}

func wtReleaseLock(key string, entry *wtLockEntry) {
	wtSharedLocksMu.Lock()
	defer wtSharedLocksMu.Unlock()
	entry.refs--
	if entry.refs == 0 && wtSharedLocks[key] == entry {
		delete(wtSharedLocks, key)
	}
}
