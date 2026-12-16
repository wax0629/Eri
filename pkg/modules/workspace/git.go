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
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultGitCommandTimeout is the default upper bound for a single local git invocation.
	DefaultGitCommandTimeout = 15 * time.Second
	// DefaultMaxGitDiffBytes is the default byte budget for returned diff patch and file contents (1 MiB).
	DefaultMaxGitDiffBytes int64 = 1 << 20

	gitMetadataMaxStdoutBytes int64 = 4 << 20
	gitMaxStderrBytes         int64 = 64 << 10
	gitCmdWaitDelay                 = 2 * time.Second
)

var (
	// ErrNotGitRepo indicates the resolved workspace directory is not a usable Git repository.
	ErrNotGitRepo = errors.New("workspace: directory is not a git repository")
	// ErrGitUnavailable indicates the local git executable could not be found or launched.
	ErrGitUnavailable = errors.New("workspace: git executable is unavailable")
	// ErrWorktreeDirty indicates a managed Git worktree has uncommitted or untracked changes.
	ErrWorktreeDirty = errors.New("workspace: git worktree has uncommitted changes")
	// ErrWorktreeExists indicates the requested Git worktree path or branch already exists.
	ErrWorktreeExists = errors.New("workspace: git worktree or branch already exists")
	// ErrWorktreeNotManaged indicates the session workspace is not a managed Git worktree under worktreesRoot.
	ErrWorktreeNotManaged = errors.New("workspace: session workspace is not a managed git worktree")
	// ErrSessionHasDedicatedWorkspace indicates the session already has a dedicated workspace binding.
	ErrSessionHasDedicatedWorkspace = errors.New("workspace: session already has a dedicated workspace")
)

type gitConfig struct {
	worktreesRoot  string
	commandTimeout time.Duration
	maxDiffBytes   int64
}

// GitOption configures a GitService instance.
type GitOption func(*gitConfig) error

// WithWorktreesRoot configures the base directory where session-managed Git worktrees are created
// at <dir>/<session_id>/<slug>. dir must be an absolute path.
func WithWorktreesRoot(dir string) GitOption {
	return func(cfg *gitConfig) error {
		cleaned, err := cleanAbsConfigDir("worktrees root", dir)
		if err != nil {
			return err
		}
		cfg.worktreesRoot = cleaned
		return nil
	}
}

// WithGitCommandTimeout sets the maximum duration allowed for a single local git invocation.
func WithGitCommandTimeout(d time.Duration) GitOption {
	return func(cfg *gitConfig) error {
		if d <= 0 {
			return fmt.Errorf("%w: git command timeout must be > 0, got %s", ErrInvalidConfig, d)
		}
		cfg.commandTimeout = d
		return nil
	}
}

// WithMaxGitDiffBytes sets the maximum byte budget for diff patches and old/new text snapshots
// returned by GetGitDiff.
func WithMaxGitDiffBytes(n int64) GitOption {
	return func(cfg *gitConfig) error {
		if n <= 0 || n == math.MaxInt64 {
			return fmt.Errorf("%w: max git diff bytes must be in [1, %d], got %d", ErrInvalidConfig, int64(math.MaxInt64-1), n)
		}
		cfg.maxDiffBytes = n
		return nil
	}
}

// GitService provides read-only Git status/diff inspection and session-managed Git worktree
// lifecycle operations using the local git CLI (zero CGO).
type GitService struct {
	wsMgr          *Manager
	worktreesRoot  string
	commandTimeout time.Duration
	maxDiffBytes   int64
}

// NewGitService constructs a GitService backed by wsMgr.
func NewGitService(wsMgr *Manager, opts ...GitOption) (*GitService, error) {
	if wsMgr == nil {
		return nil, fmt.Errorf("%w: workspace manager is nil", ErrInvalidConfig)
	}
	if err := wsMgr.requireReady(); err != nil {
		return nil, err
	}
	cfg := gitConfig{
		commandTimeout: DefaultGitCommandTimeout,
		maxDiffBytes:   DefaultMaxGitDiffBytes,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	return &GitService{
		wsMgr:          wsMgr,
		worktreesRoot:  cfg.worktreesRoot,
		commandTimeout: cfg.commandTimeout,
		maxDiffBytes:   cfg.maxDiffBytes,
	}, nil
}

// GitScope identifies the target project or session workspace for read-only Git inspection.
type GitScope struct {
	ProjectID string `json:"project_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// GitStatusEntry describes one changed or untracked file reported by git status.
type GitStatusEntry struct {
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"`
	Code      string `json:"code"`
	Staged    bool   `json:"staged"`
	Unstaged  bool   `json:"unstaged"`
	Untracked bool   `json:"untracked"`
}

// GitStatusResult summarizes the read-only Git repository state of a resolved workspace.
type GitStatusResult struct {
	IsGitRepo       bool             `json:"is_git_repo"`
	RootPath        string           `json:"root_path"`
	RepoRoot        string           `json:"repo_root,omitempty"`
	Branch          string           `json:"branch,omitempty"`
	HeadSHA         string           `json:"head_sha,omitempty"`
	Detached        bool             `json:"detached"`
	IsWorktree      bool             `json:"is_worktree"`
	ManagedWorktree bool             `json:"managed_worktree"`
	Ahead           int              `json:"ahead"`
	Behind          int              `json:"behind"`
	Clean           bool             `json:"clean"`
	Entries         []GitStatusEntry `json:"entries"`
}

// GitDiffRequest configures a read-only single-file Git diff lookup.
type GitDiffRequest struct {
	ProjectID string `json:"project_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Path      string `json:"path"`
	Staged    bool   `json:"staged"`
}

// GitDiffResult holds the structured unified patch and old/new text contents for one path.
type GitDiffResult struct {
	Path         string `json:"path"`
	OldPath      string `json:"old_path,omitempty"`
	Patch        string `json:"patch"`
	OldContent   string `json:"old_content"`
	NewContent   string `json:"new_content"`
	IsBinary     bool   `json:"is_binary"`
	IsNewFile    bool   `json:"is_new_file"`
	IsDeleted    bool   `json:"is_deleted"`
	AddedLines   int    `json:"added_lines"`
	RemovedLines int    `json:"removed_lines"`
	Truncated    bool   `json:"truncated"`
}

type gitRepoMeta struct {
	isGitRepo    bool
	repoRoot     string
	gitDir       string
	gitCommonDir string
	isWorktree   bool
	subPrefix    string // slash-separated prefix from repoRoot to resolved RootPath ("" when equal)
}

type gitCmdResult struct {
	stdout    []byte
	stderr    string
	exitCode  int
	truncated bool
}

type gitBoundedBuffer struct {
	limit     int64
	buf       bytes.Buffer
	truncated bool
}

func (b *gitBoundedBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.limit <= 0 {
		b.truncated = true
		return len(p), nil
	}
	rem := b.limit - int64(b.buf.Len())
	if rem > 0 {
		if int64(len(p)) <= rem {
			_, _ = b.buf.Write(p)
			return len(p), nil
		}
		_, _ = b.buf.Write(p[:rem])
	}
	b.truncated = true
	return len(p), nil
}

type gitParsedEntry struct {
	entry          GitStatusEntry
	repoRelPath    string
	oldRepoRelPath string
}

type gitParsedStatus struct {
	branch   string
	headSHA  string
	detached bool
	ahead    int
	behind   int
	items    []gitParsedEntry
}

type gitBlobData struct {
	exists    bool
	isBinary  bool
	isDir     bool
	isGitlink bool
	truncated bool
	content   string
}

type gitWorktreePathInfo struct {
	exists bool
	isDir  bool
}

// InspectGitStatus inspects the read-only Git status of the workspace resolved from scope.
//
// Invariant #5 §3.2 #3: when a session's dedicated directory/worktree or a bound project directory
// is missing on disk, resolution fails explicitly with ErrDedicatedWorkspaceMissing /
// ErrWorkspaceMissing and never falls back. Non-Git directories (including scratch directories)
// return GitStatusResult{IsGitRepo: false, RootPath: ...} without error.
func (s *GitService) InspectGitStatus(ctx context.Context, scope GitScope) (GitStatusResult, error) {
	if err := s.gitRequireReady(); err != nil {
		return GitStatusResult{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return GitStatusResult{}, err
	}
	resolved, err := s.gitResolveScope(c, scope)
	if err != nil {
		return GitStatusResult{}, err
	}

	meta, err := s.gitInspectRepoMeta(c, resolved.RootPath, resolved.Source == ScopeScratch)
	if err != nil {
		return GitStatusResult{}, err
	}
	if !meta.isGitRepo {
		return GitStatusResult{
			IsGitRepo: false,
			RootPath:  resolved.RootPath,
			Entries:   []GitStatusEntry{},
		}, nil
	}

	statusArgs := []string{"status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all"}
	if meta.subPrefix != "" {
		statusArgs = append(statusArgs, "--", ".")
	}
	res, err := s.gitRun(c, resolved.RootPath, gitMetadataMaxStdoutBytes, statusArgs...)
	if err != nil {
		return GitStatusResult{}, err
	}
	if res.exitCode != 0 {
		return GitStatusResult{}, fmt.Errorf("git status failed (exit %d): %s", res.exitCode, strings.TrimSpace(res.stderr))
	}
	if res.truncated {
		fallbackArgs := []string{"status", "--porcelain=v2", "--branch", "-z", "--untracked-files=normal"}
		if meta.subPrefix != "" {
			fallbackArgs = append(fallbackArgs, "--", ".")
		}
		res, err = s.gitRun(c, resolved.RootPath, gitMetadataMaxStdoutBytes, fallbackArgs...)
		if err != nil {
			return GitStatusResult{}, err
		}
		if res.exitCode != 0 {
			return GitStatusResult{}, fmt.Errorf("git status failed (exit %d): %s", res.exitCode, strings.TrimSpace(res.stderr))
		}
		if res.truncated {
			return GitStatusResult{}, fmt.Errorf("git status output exceeded %d byte limit", gitMetadataMaxStdoutBytes)
		}
	}

	parsed := gitParseStatus(res.stdout, meta.subPrefix)
	entries := make([]GitStatusEntry, len(parsed.items))
	for i := range parsed.items {
		entries[i] = parsed.items[i].entry
	}
	managed := s.gitIsManagedWorktree(scope.SessionID, resolved, meta)

	return GitStatusResult{
		IsGitRepo:       true,
		RootPath:        resolved.RootPath,
		RepoRoot:        meta.repoRoot,
		Branch:          parsed.branch,
		HeadSHA:         parsed.headSHA,
		Detached:        parsed.detached,
		IsWorktree:      meta.isWorktree,
		ManagedWorktree: managed,
		Ahead:           parsed.ahead,
		Behind:          parsed.behind,
		Clean:           len(entries) == 0,
		Entries:         entries,
	}, nil
}

// GetGitDiff returns the read-only unified patch and bounded old/new text contents for req.Path.
//
// req.Path must be a workspace-relative path without ".." traversal. Binary files and oversized
// files are detected and bounded by MaxGitDiffBytes so large or binary artifacts never exhaust memory.
// Invariant #5 §3.2 #3 is strictly preserved.
func (s *GitService) GetGitDiff(ctx context.Context, req GitDiffRequest) (GitDiffResult, error) {
	if err := s.gitRequireReady(); err != nil {
		return GitDiffResult{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return GitDiffResult{}, err
	}
	relPath, err := NormalizeRelPath(req.Path)
	if err != nil {
		return GitDiffResult{}, err
	}
	if relPath == "." {
		return GitDiffResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
	}
	resolved, err := s.gitResolveScope(c, GitScope{ProjectID: req.ProjectID, SessionID: req.SessionID})
	if err != nil {
		return GitDiffResult{}, err
	}

	meta, err := s.gitInspectRepoMeta(c, resolved.RootPath, resolved.Source == ScopeScratch)
	if err != nil {
		return GitDiffResult{}, err
	}
	if !meta.isGitRepo {
		return GitDiffResult{}, fmt.Errorf("%w: %s", ErrNotGitRepo, resolved.RootPath)
	}

	repoRelPath := gitJoinRepoRel(meta.subPrefix, relPath)
	wtInfo, err := gitStatWorktreePath(resolved.RootPath, relPath)
	if err != nil {
		return GitDiffResult{}, err
	}
	isGitlink := false
	if wtInfo.isDir {
		gitlink, glErr := s.gitIsGitlinkPath(c, meta.repoRoot, repoRelPath)
		if glErr != nil {
			return GitDiffResult{}, glErr
		}
		if !gitlink {
			return GitDiffResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
		}
		isGitlink = true
	}

	var statusArgs []string
	if req.Staged {
		statusArgs = []string{"status", "--porcelain=v2", "-z", "--untracked-files=no"}
		if meta.subPrefix != "" {
			statusArgs = append(statusArgs, "--", ".")
		}
	} else {
		statusArgs = []string{"--literal-pathspecs", "status", "--porcelain=v2", "-z", "--untracked-files=all", "--", relPath}
	}
	stRes, err := s.gitRun(c, resolved.RootPath, gitMetadataMaxStdoutBytes, statusArgs...)
	if err != nil {
		return GitDiffResult{}, err
	}
	if stRes.exitCode != 0 {
		return GitDiffResult{}, fmt.Errorf("git status failed (exit %d): %s", stRes.exitCode, strings.TrimSpace(stRes.stderr))
	}
	if stRes.truncated {
		return GitDiffResult{}, fmt.Errorf("git status output exceeded %d byte limit", gitMetadataMaxStdoutBytes)
	}
	parsedStatus := gitParseStatus(stRes.stdout, meta.subPrefix)

	var matched *gitParsedEntry
	for i := range parsedStatus.items {
		if parsedStatus.items[i].entry.Path == relPath {
			matched = &parsedStatus.items[i]
			break
		}
	}

	if !req.Staged && matched != nil && matched.entry.Untracked {
		return s.gitBuildUntrackedDiff(resolved.RootPath, relPath)
	}
	return s.gitBuildTrackedDiff(c, resolved.RootPath, meta, relPath, req.Staged, matched, wtInfo, isGitlink)
}

func (s *GitService) gitBuildUntrackedDiff(rootPath, relPath string) (GitDiffResult, error) {
	newBlob, err := gitReadWorktreeFileBounded(rootPath, relPath, s.maxDiffBytes)
	if err != nil {
		return GitDiffResult{}, err
	}
	if newBlob.isDir {
		return GitDiffResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
	}
	if !newBlob.exists {
		return GitDiffResult{}, fmt.Errorf("%w: %s", ErrFileNotFound, relPath)
	}
	if newBlob.isBinary {
		return GitDiffResult{
			Path:      relPath,
			IsBinary:  true,
			IsNewFile: true,
		}, nil
	}

	diffSummary := BuildUnifiedDiff(relPath, "", newBlob.content, true)
	patchText := diffSummary.Patch
	truncated := newBlob.truncated
	if int64(len(patchText)) > s.maxDiffBytes {
		patchText = gitTruncateUTF8(patchText, s.maxDiffBytes)
		truncated = true
	}

	return GitDiffResult{
		Path:         relPath,
		Patch:        patchText,
		OldContent:   "",
		NewContent:   newBlob.content,
		IsBinary:     false,
		IsNewFile:    true,
		IsDeleted:    false,
		AddedLines:   diffSummary.AddedLines,
		RemovedLines: 0,
		Truncated:    truncated,
	}, nil
}

func (s *GitService) gitBuildTrackedDiff(
	ctx context.Context,
	rootPath string,
	meta gitRepoMeta,
	relPath string,
	staged bool,
	matched *gitParsedEntry,
	wtInfo gitWorktreePathInfo,
	isGitlink bool,
) (GitDiffResult, error) {
	repoRelPath := gitJoinRepoRel(meta.subPrefix, relPath)
	isUnmerged := matched != nil && gitIsUnmergedCode(matched.entry.Code)
	if isUnmerged && staged {
		// Unmerged entries are reported as unstaged only (Staged: false, Unstaged: true).
		return GitDiffResult{Path: relPath}, nil
	}

	var (
		oldDisplayPath string
		oldRepoRelPath string
		oldBlob        gitBlobData
		newBlob        gitBlobData
		err            error
	)

	if staged {
		oldRepoRelPath = repoRelPath
		if matched != nil && matched.entry.Staged && matched.oldRepoRelPath != "" {
			oldDisplayPath = matched.entry.OldPath
			oldRepoRelPath = matched.oldRepoRelPath
		}
		oldBlob, err = s.gitReadObjectBounded(ctx, meta.repoRoot, "HEAD:"+oldRepoRelPath)
		if err != nil {
			return GitDiffResult{}, err
		}
		newBlob, err = s.gitReadObjectBounded(ctx, meta.repoRoot, ":"+repoRelPath)
		if err != nil {
			return GitDiffResult{}, err
		}
		if isGitlink {
			if !oldBlob.exists {
				if inHead, headErr := s.gitHasTreeGitlink(ctx, meta.repoRoot, oldRepoRelPath); headErr == nil && inHead {
					oldBlob = gitBlobData{exists: true, isGitlink: true}
				}
			}
			if !newBlob.exists {
				if inIdx, idxErr := s.gitHasIndexGitlink(ctx, meta.repoRoot, repoRelPath); idxErr == nil && inIdx {
					newBlob = gitBlobData{exists: true, isGitlink: true}
				}
			}
		}
		if !oldBlob.exists && !newBlob.exists {
			if wtInfo.isDir {
				return GitDiffResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
			}
			if wtInfo.exists || (matched != nil && matched.entry.Untracked) {
				return GitDiffResult{Path: relPath}, nil
			}
			return GitDiffResult{}, fmt.Errorf("%w: %s", ErrFileNotFound, relPath)
		}
	} else {
		oldBlob, err = s.gitReadObjectBounded(ctx, meta.repoRoot, ":"+repoRelPath)
		if err != nil {
			return GitDiffResult{}, err
		}
		if !oldBlob.exists && isGitlink {
			if inIdx, idxErr := s.gitHasIndexGitlink(ctx, meta.repoRoot, repoRelPath); idxErr == nil && inIdx {
				oldBlob = gitBlobData{exists: true, isGitlink: true}
			}
		}
		// Fallback for unmerged files where stage 0 does not exist: try stage 1 (common ancestor) or HEAD.
		if !oldBlob.exists && isUnmerged {
			oldBlob, err = s.gitReadObjectBounded(ctx, meta.repoRoot, ":1:"+repoRelPath)
			if err != nil {
				return GitDiffResult{}, err
			}
			if !oldBlob.exists {
				oldBlob, err = s.gitReadObjectBounded(ctx, meta.repoRoot, "HEAD:"+repoRelPath)
				if err != nil {
					return GitDiffResult{}, err
				}
			}
		}
		newBlob, err = gitReadWorktreeFileBounded(rootPath, relPath, s.maxDiffBytes)
		if err != nil {
			return GitDiffResult{}, err
		}
		if newBlob.isDir && !oldBlob.isGitlink && !isGitlink {
			return GitDiffResult{}, fmt.Errorf("%w: %s", ErrIsDirectory, relPath)
		}
		if !oldBlob.exists && !newBlob.exists {
			if matched != nil && matched.entry.Staged {
				return GitDiffResult{Path: relPath}, nil
			}
			return GitDiffResult{}, fmt.Errorf("%w: %s", ErrFileNotFound, relPath)
		}
	}

	isNewFile := !oldBlob.exists && newBlob.exists
	isDeleted := oldBlob.exists && !newBlob.exists

	if oldBlob.isBinary || newBlob.isBinary {
		return GitDiffResult{
			Path:      relPath,
			OldPath:   oldDisplayPath,
			IsBinary:  true,
			IsNewFile: isNewFile,
			IsDeleted: isDeleted,
		}, nil
	}

	if isUnmerged {
		// git diff outputs a 3-way combined diff ("diff --cc" / "@@@") for unmerged paths.
		// Generate a standard 2-way unified diff directly from OldContent -> NewContent so the
		// patch, line counts, and side-by-side contents are completely self-consistent.
		diffSummary := BuildUnifiedDiff(relPath, oldBlob.content, newBlob.content, isNewFile)
		patchText := diffSummary.Patch
		patchTruncated := false
		if int64(len(patchText)) > s.maxDiffBytes {
			patchText = gitTruncateUTF8(patchText, s.maxDiffBytes)
			patchTruncated = true
		}
		return GitDiffResult{
			Path:         relPath,
			OldPath:      oldDisplayPath,
			Patch:        patchText,
			OldContent:   oldBlob.content,
			NewContent:   newBlob.content,
			IsBinary:     false,
			IsNewFile:    isNewFile,
			IsDeleted:    isDeleted,
			AddedLines:   diffSummary.AddedLines,
			RemovedLines: diffSummary.RemovedLines,
			Truncated:    oldBlob.truncated || newBlob.truncated || patchTruncated,
		}, nil
	}

	diffPaths := []string{repoRelPath}
	relativePrefix := meta.subPrefix
	if staged && oldRepoRelPath != "" && oldRepoRelPath != repoRelPath {
		diffPaths = []string{oldRepoRelPath, repoRelPath}
		if relativePrefix != "" && !strings.HasPrefix(oldRepoRelPath, relativePrefix+"/") {
			// Cross-subtree rename: keep repo-relative paths so git diff -M preserves rename headers.
			relativePrefix = ""
		}
	}
	patchBytes, patchTruncated, err := s.gitDiffPatch(ctx, meta.repoRoot, staged, relativePrefix, diffPaths)
	if err != nil {
		return GitDiffResult{}, err
	}
	if gitIsBinaryPatch(patchBytes) {
		return GitDiffResult{
			Path:      relPath,
			OldPath:   oldDisplayPath,
			IsBinary:  true,
			IsNewFile: isNewFile,
			IsDeleted: isDeleted,
		}, nil
	}

	patchText := string(patchBytes)
	if patchTruncated {
		patchText = gitTruncateUTF8(patchText, s.maxDiffBytes)
	}

	added, removed := gitCountPatchLines(patchText)
	if patchTruncated {
		if numAdded, numRemoved, ok := s.gitDiffNumstat(ctx, meta.repoRoot, staged, relativePrefix, diffPaths); ok {
			added, removed = numAdded, numRemoved
		}
	}

	return GitDiffResult{
		Path:         relPath,
		OldPath:      oldDisplayPath,
		Patch:        patchText,
		OldContent:   oldBlob.content,
		NewContent:   newBlob.content,
		IsBinary:     false,
		IsNewFile:    isNewFile,
		IsDeleted:    isDeleted,
		AddedLines:   added,
		RemovedLines: removed,
		Truncated:    oldBlob.truncated || newBlob.truncated || patchTruncated,
	}, nil
}

func (s *GitService) gitDiffPatch(ctx context.Context, repoRoot string, staged bool, relativePrefix string, repoPaths []string) ([]byte, bool, error) {
	args := []string{
		"--literal-pathspecs",
		"-c", "diff.noprefix=false",
		"-c", "diff.mnemonicPrefix=false",
		"diff",
		"--no-ext-diff",
		"--no-textconv",
		"--color=never",
		"-M",
	}
	if staged {
		args = append(args, "--cached")
	}
	if relativePrefix != "" {
		args = append(args, "--relative="+relativePrefix)
	}
	args = append(args, "--")
	args = append(args, repoPaths...)

	res, err := s.gitRun(ctx, repoRoot, s.maxDiffBytes, args...)
	if err != nil {
		return nil, false, err
	}
	if res.exitCode != 0 {
		return nil, false, fmt.Errorf("git diff failed (exit %d): %s", res.exitCode, strings.TrimSpace(res.stderr))
	}
	return res.stdout, res.truncated, nil
}

func (s *GitService) gitDiffNumstat(ctx context.Context, repoRoot string, staged bool, relativePrefix string, repoPaths []string) (int, int, bool) {
	args := []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--numstat", "-M"}
	if staged {
		args = append(args, "--cached")
	}
	if relativePrefix != "" {
		args = append(args, "--relative="+relativePrefix)
	}
	args = append(args, "--")
	args = append(args, repoPaths...)

	res, err := s.gitRun(ctx, repoRoot, gitMaxStderrBytes, args...)
	if err != nil || res.exitCode != 0 {
		return 0, 0, false
	}
	var added, removed int
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(res.stdout)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 2 || parts[0] == "-" || parts[1] == "-" {
			continue
		}
		a, errA := strconv.Atoi(parts[0])
		r, errR := strconv.Atoi(parts[1])
		if errA != nil || errR != nil {
			continue
		}
		added += a
		removed += r
		found = true
	}
	return added, removed, found
}

func (s *GitService) gitReadObjectBounded(ctx context.Context, repoRoot, spec string) (gitBlobData, error) {
	readBudget := max(s.maxDiffBytes, int64(binarySniffBytes))
	// Reserve room for the batch header line ("<oid> <type> <size>\n" or "<spec> missing\n") plus trailing newline.
	headerReserve := int64(len(spec)) + 129
	totalLimit := readBudget
	if totalLimit > math.MaxInt64-headerReserve {
		totalLimit = math.MaxInt64
	} else {
		totalLimit += headerReserve
	}
	res, err := s.gitRunWithStdin(ctx, repoRoot, strings.NewReader(spec+"\n"), totalLimit, "cat-file", "--batch")
	if err != nil {
		return gitBlobData{}, err
	}
	if res.exitCode != 0 {
		return gitBlobData{}, fmt.Errorf("git cat-file --batch %q failed (exit %d): %s", spec, res.exitCode, strings.TrimSpace(res.stderr))
	}

	nlIdx := bytes.IndexByte(res.stdout, '\n')
	if nlIdx < 0 {
		return gitBlobData{exists: false}, nil
	}
	header := strings.TrimSuffix(string(res.stdout[:nlIdx]), "\r")
	if header == spec+" missing" {
		return gitBlobData{exists: false}, nil
	}

	fields := strings.Fields(header)
	if len(fields) == 2 && (fields[1] == "submodule" || fields[1] == "missing") {
		// Submodule gitlink entries emit "<oid> submodule" (Git 2.45+) or "<oid> missing".
		return gitBlobData{exists: true, isGitlink: true}, nil
	}
	if len(fields) != 3 {
		return gitBlobData{}, fmt.Errorf("unexpected git cat-file header %q", header)
	}
	objType := fields[1]
	switch objType {
	case "blob":
		// handled below
	case "tree":
		return gitBlobData{}, fmt.Errorf("%w: %s", ErrIsDirectory, spec)
	case "commit":
		return gitBlobData{exists: true, isGitlink: true}, nil
	default:
		return gitBlobData{exists: true}, nil
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return gitBlobData{}, fmt.Errorf("parse git object size from %q: %w", header, err)
	}
	if size == 0 {
		return gitBlobData{exists: true}, nil
	}

	body := res.stdout[nlIdx+1:]
	if int64(len(body)) > size {
		body = body[:size]
	}
	readTruncated := int64(len(body)) < size
	if gitSniffBinary(body, readTruncated) {
		return gitBlobData{exists: true, isBinary: true}, nil
	}
	truncated := readTruncated || size > s.maxDiffBytes || int64(len(body)) > s.maxDiffBytes
	content := string(body)
	if truncated {
		content = gitTruncateUTF8(content, s.maxDiffBytes)
	}
	return gitBlobData{
		exists:    true,
		isBinary:  false,
		truncated: truncated,
		content:   content,
	}, nil
}

func gitReadWorktreeFileBounded(rootPath, relPath string, maxBytes int64) (gitBlobData, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return gitBlobData{}, fmt.Errorf("%w: %s: %w", ErrWorkspaceMissing, rootPath, err)
	}
	defer func() { _ = root.Close() }()

	realRoot, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return gitBlobData{}, fmt.Errorf("%w: %s: %w", ErrWorkspaceMissing, rootPath, err)
	}
	realRoot = filepath.Clean(realRoot)

	resolved, err := resolveRelPathInRoot(root, realRoot, relPath, false)
	if err != nil {
		if errors.Is(err, ErrNotDirectory) {
			return gitBlobData{exists: false}, nil
		}
		return gitBlobData{}, err
	}
	if !resolved.Exists {
		return gitBlobData{exists: false}, nil
	}
	if resolved.FinalSymlink {
		// Match Git symlink storage: inspect the link target string without following outside rootPath.
		linkOS := filepath.Join(realRoot, filepath.FromSlash(resolved.CanonicalRel))
		target, readErr := os.Readlink(linkOS)
		if readErr != nil {
			return gitBlobData{}, fmt.Errorf("readlink %s: %w", relPath, readErr)
		}
		if gitSniffBinary([]byte(target), false) {
			return gitBlobData{exists: true, isBinary: true}, nil
		}
		truncated := int64(len(target)) > maxBytes
		if truncated {
			target = gitTruncateUTF8(target, maxBytes)
		}
		return gitBlobData{exists: true, truncated: truncated, content: target}, nil
	}
	if resolved.IsDir {
		return gitBlobData{exists: true, isDir: true}, nil
	}
	if !resolved.Mode.IsRegular() {
		return gitBlobData{}, fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, relPath)
	}

	f, err := openRegularFileNoBlock(root, resolved.CanonicalRel)
	if err != nil {
		return gitBlobData{}, classifyRootErr(relPath, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return gitBlobData{}, fmt.Errorf("stat %s: %w", relPath, err)
	}
	if info.IsDir() {
		return gitBlobData{exists: true, isDir: true}, nil
	}
	if !info.Mode().IsRegular() {
		return gitBlobData{}, fmt.Errorf("%w: %s is not a regular file", ErrInvalidInput, relPath)
	}

	readBudget := max(maxBytes, int64(binarySniffBytes))
	data, err := io.ReadAll(io.LimitReader(f, readBudget+1))
	if err != nil {
		return gitBlobData{}, fmt.Errorf("read %s: %w", relPath, err)
	}
	readTruncated := int64(len(data)) > readBudget
	if readTruncated {
		data = data[:readBudget]
	}
	if gitSniffBinary(data, readTruncated) {
		return gitBlobData{exists: true, isBinary: true}, nil
	}
	truncated := readTruncated || int64(len(data)) > maxBytes || info.Size() > maxBytes
	content := string(data)
	if truncated {
		content = gitTruncateUTF8(content, maxBytes)
	}
	return gitBlobData{
		exists:    true,
		isBinary:  false,
		truncated: truncated,
		content:   content,
	}, nil
}

func gitSniffBinary(data []byte, truncated bool) bool {
	if len(data) == 0 {
		return false
	}
	sample := data
	if truncated {
		// Trim up to 3 trailing bytes in case the read budget split a multi-byte UTF-8 rune.
		for trim := 0; trim < 3 && len(sample) > 0 && !utf8.Valid(sample); trim++ {
			sample = sample[:len(sample)-1]
		}
	}
	return isBinaryContent(sample)
}

func (s *GitService) gitRequireReady() error {
	if s == nil || s.wsMgr == nil {
		return fmt.Errorf("%w: git service is nil", ErrInvalidConfig)
	}
	return s.wsMgr.requireReady()
}

func gitStatWorktreePath(rootPath, relPath string) (gitWorktreePathInfo, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return gitWorktreePathInfo{}, fmt.Errorf("%w: %s: %w", ErrWorkspaceMissing, rootPath, err)
	}
	defer func() { _ = root.Close() }()

	realRoot, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return gitWorktreePathInfo{}, fmt.Errorf("%w: %s: %w", ErrWorkspaceMissing, rootPath, err)
	}
	resolved, err := resolveRelPathInRoot(root, filepath.Clean(realRoot), relPath, false)
	if err != nil {
		if errors.Is(err, ErrNotDirectory) {
			return gitWorktreePathInfo{}, nil
		}
		return gitWorktreePathInfo{}, err
	}
	if !resolved.Exists {
		return gitWorktreePathInfo{}, nil
	}
	return gitWorktreePathInfo{
		exists: true,
		isDir:  resolved.IsDir && !resolved.FinalSymlink,
	}, nil
}

func (s *GitService) gitIsGitlinkPath(ctx context.Context, repoRoot, repoRelPath string) (bool, error) {
	inIdx, err := s.gitHasIndexGitlink(ctx, repoRoot, repoRelPath)
	if err != nil {
		return false, err
	}
	if inIdx {
		return true, nil
	}
	return s.gitHasTreeGitlink(ctx, repoRoot, repoRelPath)
}

func (s *GitService) gitHasIndexGitlink(ctx context.Context, repoRoot, repoRelPath string) (bool, error) {
	res, err := s.gitRun(ctx, repoRoot, gitMetadataMaxStdoutBytes, "--literal-pathspecs", "ls-files", "--stage", "-z", "--", repoRelPath)
	if err != nil {
		return false, err
	}
	if res.exitCode != 0 {
		return false, nil
	}
	for _, rec := range bytes.Split(res.stdout, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaPart, pathPart, ok := strings.Cut(string(rec), "\t")
		if !ok || pathPart != repoRelPath {
			continue
		}
		if strings.HasPrefix(metaPart, "160000 ") {
			return true, nil
		}
	}
	return false, nil
}

func (s *GitService) gitHasTreeGitlink(ctx context.Context, repoRoot, repoRelPath string) (bool, error) {
	res, err := s.gitRun(ctx, repoRoot, gitMetadataMaxStdoutBytes, "--literal-pathspecs", "ls-tree", "-z", "HEAD", "--", repoRelPath)
	if err != nil {
		return false, err
	}
	if res.exitCode != 0 {
		return false, nil
	}
	for _, rec := range bytes.Split(res.stdout, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaPart, pathPart, ok := strings.Cut(string(rec), "\t")
		if !ok || pathPart != repoRelPath {
			continue
		}
		if strings.HasPrefix(metaPart, "160000 commit ") {
			return true, nil
		}
	}
	return false, nil
}

func (s *GitService) gitResolveScope(ctx context.Context, scope GitScope) (ResolvedWorkspace, error) {
	return s.wsMgr.resolveTargetWorkspace(ctx, scope.SessionID, scope.ProjectID)
}

func (s *GitService) gitInspectRepoMeta(ctx context.Context, rootPath string, isScratch bool) (gitRepoMeta, error) {
	res, err := s.gitRun(
		ctx,
		rootPath,
		gitMetadataMaxStdoutBytes,
		"rev-parse",
		"--is-inside-work-tree",
		"--show-toplevel",
		"--git-dir",
		"--git-common-dir",
	)
	if err != nil {
		return gitRepoMeta{}, err
	}
	if res.exitCode != 0 {
		if gitIsNotRepoErr(res.stderr) {
			return gitRepoMeta{isGitRepo: false}, nil
		}
		return gitRepoMeta{}, fmt.Errorf("git rev-parse failed (exit %d): %s", res.exitCode, strings.TrimSpace(res.stderr))
	}

	lines := strings.Split(strings.TrimRight(string(res.stdout), "\r\n"), "\n")
	if len(lines) < 4 {
		return gitRepoMeta{isGitRepo: false}, nil
	}
	if strings.TrimSpace(lines[0]) != "true" {
		return gitRepoMeta{isGitRepo: false}, nil
	}

	canonRoot := gitCanonicalPath(rootPath)
	repoRoot := gitCanonicalPath(strings.TrimSuffix(lines[1], "\r"))
	gitDir := gitResolveDirPath(rootPath, strings.TrimSuffix(lines[2], "\r"))
	gitCommonDir := gitResolveDirPath(rootPath, strings.TrimSuffix(lines[3], "\r"))

	// Prevent an unbound scratch directory (for example under ./.runtime/dev/scratch/) from
	// accidentally inheriting an ancestor repository unless the scratch directory itself is a repo.
	if isScratch && repoRoot != canonRoot && !wtIsStrictSubpath(canonRoot, repoRoot) {
		return gitRepoMeta{isGitRepo: false}, nil
	}

	subPrefix := ""
	if rel, relErr := filepath.Rel(repoRoot, canonRoot); relErr == nil && rel != "." && rel != "" &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
		subPrefix = filepath.ToSlash(rel)
	}

	return gitRepoMeta{
		isGitRepo:    true,
		repoRoot:     repoRoot,
		gitDir:       gitDir,
		gitCommonDir: gitCommonDir,
		isWorktree:   gitDir != "" && gitCommonDir != "" && gitDir != gitCommonDir,
		subPrefix:    subPrefix,
	}, nil
}

func (s *GitService) gitIsManagedWorktree(sessionID string, resolved ResolvedWorkspace, meta gitRepoMeta) bool {
	if s.worktreesRoot == "" || sessionID == "" || !resolved.Dedicated || resolved.Source != ScopeSession || !meta.isWorktree {
		return false
	}
	if err := wtValidateSessionSegment(sessionID); err != nil {
		return false
	}
	sessionRoot := gitCanonicalPath(filepath.Join(s.worktreesRoot, sessionID))
	canonWT := gitCanonicalPath(resolved.RootPath)
	return wtIsStrictSubpath(sessionRoot, canonWT)
}

func (s *GitService) gitRun(ctx context.Context, dir string, maxStdoutBytes int64, args ...string) (gitCmdResult, error) {
	return s.gitRunWithStdin(ctx, dir, nil, maxStdoutBytes, args...)
}

func (s *GitService) gitRunWithStdin(ctx context.Context, dir string, stdin io.Reader, maxStdoutBytes int64, args ...string) (gitCmdResult, error) {
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return gitCmdResult{}, err
	}
	runCtx, cancel := context.WithTimeout(c, s.commandTimeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+3)
	fullArgs = append(fullArgs, "--no-optional-locks", "-c", "core.quotepath=false")
	fullArgs = append(fullArgs, args...)

	// #nosec G204 -- invokes fixed "git" executable with --no-optional-locks, non-interactive env, and validated args.
	cmd := exec.CommandContext(runCtx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = gitFilteredEnv(os.Environ())
	cmd.WaitDelay = gitCmdWaitDelay
	if stdin != nil {
		cmd.Stdin = stdin
	}

	stdoutBuf := &gitBoundedBuffer{limit: maxStdoutBytes}
	stderrBuf := &gitBoundedBuffer{limit: gitMaxStderrBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	if err == nil {
		return gitCmdResult{
			stdout:    stdoutBuf.buf.Bytes(),
			stderr:    stderrBuf.buf.String(),
			exitCode:  0,
			truncated: stdoutBuf.truncated,
		}, nil
	}

	if errors.Is(err, exec.ErrNotFound) {
		return gitCmdResult{}, fmt.Errorf("%w: %w", ErrGitUnavailable, err)
	}
	if runCtx.Err() != nil {
		return gitCmdResult{}, fmt.Errorf("git %s: %w", gitSafeCmdLabel(args), runCtx.Err())
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return gitCmdResult{
			stdout:    stdoutBuf.buf.Bytes(),
			stderr:    stderrBuf.buf.String(),
			exitCode:  exitErr.ExitCode(),
			truncated: stdoutBuf.truncated,
		}, nil
	}
	return gitCmdResult{}, fmt.Errorf("%w: %w", ErrGitUnavailable, err)
}

func gitSafeCmdLabel(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		if !strings.HasPrefix(args[i], "-") {
			return args[i]
		}
	}
	return "command"
}

func gitFilteredEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+3)
	for _, kv := range environ {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(key) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_COMMON_DIR",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_PREFIX",
			"GIT_TERMINAL_PROMPT",
			"GCM_INTERACTIVE",
			"LC_ALL",
			"LC_MESSAGES":
			continue
		default:
			out = append(out, kv)
		}
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "LC_ALL=C")
	return out
}

func gitCanonicalPath(p string) string {
	cleaned := filepath.Clean(p)
	return filepath.Clean(canonicalizeHostPath(cleaned))
}

func gitResolveDirPath(baseDir, raw string) string {
	if raw == "" {
		return ""
	}
	p := filepath.FromSlash(raw)
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseDir, p)
	}
	return gitCanonicalPath(p)
}

func gitIsNotRepoErr(stderr string) bool {
	msg := strings.ToLower(stderr)
	return strings.Contains(msg, "not a git repository") ||
		strings.Contains(msg, "must be run in a work tree")
}

func gitParseStatus(raw []byte, subPrefix string) gitParsedStatus {
	parsed := gitParsedStatus{
		items: make([]gitParsedEntry, 0),
	}
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		switch {
		case strings.HasPrefix(tok, "# "):
			gitParseBranchHeader(&parsed, tok)
		case strings.HasPrefix(tok, "1 "):
			if item, ok := gitParseOrdinaryEntry(tok, subPrefix); ok {
				parsed.items = append(parsed.items, item)
			}
		case strings.HasPrefix(tok, "2 "):
			origPath := ""
			if i+1 < len(tokens) {
				origPath = string(tokens[i+1])
				i++
			}
			if item, ok := gitParseRenameEntry(tok, origPath, subPrefix); ok {
				parsed.items = append(parsed.items, item)
			}
		case strings.HasPrefix(tok, "u "):
			if item, ok := gitParseUnmergedEntry(tok, subPrefix); ok {
				parsed.items = append(parsed.items, item)
			}
		case strings.HasPrefix(tok, "? "):
			repoRel := tok[2:]
			parsed.items = append(parsed.items, gitParsedEntry{
				entry: GitStatusEntry{
					Path:      gitTrimSubdirPrefix(repoRel, subPrefix),
					Code:      "??",
					Untracked: true,
				},
				repoRelPath: repoRel,
			})
		}
	}

	slices.SortFunc(parsed.items, func(a, b gitParsedEntry) int {
		if c := cmp.Compare(a.entry.Path, b.entry.Path); c != 0 {
			return c
		}
		if c := cmp.Compare(a.entry.OldPath, b.entry.OldPath); c != 0 {
			return c
		}
		return cmp.Compare(a.entry.Code, b.entry.Code)
	})
	return parsed
}

func gitParseBranchHeader(out *gitParsedStatus, line string) {
	rest := strings.TrimPrefix(line, "# ")
	switch {
	case strings.HasPrefix(rest, "branch.oid "):
		oid := strings.TrimSpace(strings.TrimPrefix(rest, "branch.oid "))
		if oid != "(initial)" {
			out.headSHA = oid
		}
	case strings.HasPrefix(rest, "branch.head "):
		head := strings.TrimSpace(strings.TrimPrefix(rest, "branch.head "))
		if head == "(detached)" {
			out.detached = true
			out.branch = ""
		} else {
			out.detached = false
			out.branch = head
		}
	case strings.HasPrefix(rest, "branch.ab "):
		fields := strings.Fields(strings.TrimPrefix(rest, "branch.ab "))
		for _, f := range fields {
			if strings.HasPrefix(f, "+") {
				if n, err := strconv.Atoi(strings.TrimPrefix(f, "+")); err == nil && n >= 0 {
					out.ahead = n
				}
			} else if strings.HasPrefix(f, "-") {
				if n, err := strconv.Atoi(strings.TrimPrefix(f, "-")); err == nil && n >= 0 {
					out.behind = n
				}
			}
		}
	}
}

func gitParseOrdinaryEntry(tok, subPrefix string) (gitParsedEntry, bool) {
	// Format: 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>
	parts := strings.SplitN(tok, " ", 9)
	if len(parts) < 9 || len(parts[1]) != 2 {
		return gitParsedEntry{}, false
	}
	xy := parts[1]
	repoRel := parts[8]
	return gitParsedEntry{
		entry: GitStatusEntry{
			Path:     gitTrimSubdirPrefix(repoRel, subPrefix),
			Code:     gitFormatCode(xy),
			Staged:   xy[0] != '.',
			Unstaged: xy[1] != '.',
		},
		repoRelPath: repoRel,
	}, true
}

func gitParseRenameEntry(tok, origPath, subPrefix string) (gitParsedEntry, bool) {
	// Format: 2 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <X><score> <path>\0<origPath>
	parts := strings.SplitN(tok, " ", 10)
	if len(parts) < 10 || len(parts[1]) != 2 {
		return gitParsedEntry{}, false
	}
	xy := parts[1]
	repoRel := parts[9]
	return gitParsedEntry{
		entry: GitStatusEntry{
			Path:     gitTrimSubdirPrefix(repoRel, subPrefix),
			OldPath:  gitTrimSubdirPrefix(origPath, subPrefix),
			Code:     gitFormatCode(xy),
			Staged:   xy[0] != '.',
			Unstaged: xy[1] != '.',
		},
		repoRelPath:    repoRel,
		oldRepoRelPath: origPath,
	}, true
}

func gitParseUnmergedEntry(tok, subPrefix string) (gitParsedEntry, bool) {
	// Format: u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
	parts := strings.SplitN(tok, " ", 11)
	if len(parts) < 11 || len(parts[1]) != 2 {
		return gitParsedEntry{}, false
	}
	xy := parts[1]
	repoRel := parts[10]
	return gitParsedEntry{
		entry: GitStatusEntry{
			Path:     gitTrimSubdirPrefix(repoRel, subPrefix),
			Code:     gitFormatCode(xy),
			Staged:   false,
			Unstaged: true,
		},
		repoRelPath: repoRel,
	}, true
}

func gitFormatCode(xy string) string {
	return strings.ReplaceAll(xy, ".", " ")
}

func gitIsUnmergedCode(code string) bool {
	switch code {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	default:
		return false
	}
}

func gitTrimSubdirPrefix(repoRel, subPrefix string) string {
	if subPrefix == "" {
		return repoRel
	}
	prefix := subPrefix + "/"
	if strings.HasPrefix(repoRel, prefix) {
		return strings.TrimPrefix(repoRel, prefix)
	}
	return repoRel
}

func gitJoinRepoRel(subPrefix, relPath string) string {
	if subPrefix == "" {
		return relPath
	}
	return path.Join(subPrefix, relPath)
}

func gitIsBinaryPatch(patch []byte) bool {
	if len(patch) == 0 {
		return false
	}
	for _, line := range strings.Split(string(patch), "\n") {
		if strings.HasPrefix(line, "GIT binary patch") {
			return true
		}
		if strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(strings.TrimRight(line, "\r"), " differ") {
			return true
		}
		if strings.HasPrefix(line, "@@ ") {
			return false
		}
	}
	return false
}

func gitCountPatchLines(patch string) (added, removed int) {
	if patch == "" {
		return 0, 0
	}
	inHunk := false
	remOld, remNew := 0, 0
	for _, rawLine := range strings.Split(patch, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if !inHunk {
			if o, n, ok := gitParseHunkHeader(line); ok {
				inHunk = true
				remOld, remNew = o, n
			}
			continue
		}
		if remOld == 0 && remNew == 0 {
			inHunk = false
			if o, n, ok := gitParseHunkHeader(line); ok {
				inHunk = true
				remOld, remNew = o, n
			}
			continue
		}
		if line == "" {
			continue
		}
		switch line[0] {
		case '+':
			added++
			if remNew > 0 {
				remNew--
			}
		case '-':
			removed++
			if remOld > 0 {
				remOld--
			}
		case ' ':
			if remOld > 0 {
				remOld--
			}
			if remNew > 0 {
				remNew--
			}
		case '\\':
			// "\ No newline at end of file" does not consume old/new line counts.
		default:
			inHunk = false
			if o, n, ok := gitParseHunkHeader(line); ok {
				inHunk = true
				remOld, remNew = o, n
			}
		}
	}
	return added, removed
}

func gitParseHunkHeader(line string) (oldCount, newCount int, ok bool) {
	if !strings.HasPrefix(line, "@@ -") {
		return 0, 0, false
	}
	rest := strings.TrimPrefix(line, "@@ -")
	endIdx := strings.Index(rest, " @@")
	if endIdx <= 0 {
		return 0, 0, false
	}
	ranges := strings.Fields(rest[:endIdx])
	if len(ranges) < 2 || !strings.HasPrefix(ranges[1], "+") {
		return 0, 0, false
	}
	o, okO := gitParseHunkCount(ranges[0])
	n, okN := gitParseHunkCount(strings.TrimPrefix(ranges[1], "+"))
	if !okO || !okN {
		return 0, 0, false
	}
	return o, n, true
}

func gitParseHunkCount(spec string) (int, bool) {
	_, countStr, hasComma := strings.Cut(spec, ",")
	if !hasComma {
		return 1, true
	}
	n, err := strconv.Atoi(countStr)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func gitTruncateUTF8(s string, maxBytes int64) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if int64(len(s)) <= maxBytes {
		return s
	}
	limit := len(s)
	if maxBytes < int64(limit) {
		limit = int(maxBytes)
	}
	cut := utf8SafeCut(s, limit)
	if cut > limit {
		// When maxBytes is smaller than a single multi-byte UTF-8 rune, return empty rather than exceeding limit.
		return ""
	}
	return s[:cut]
}
