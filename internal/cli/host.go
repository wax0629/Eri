package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
	"github.com/wax0629/eri/pkg/tools"
)

const (
	defaultHostCloseTimeout = 30 * time.Second

	// DefaultLayer1SystemPrompt is the byte-stable base Layer 1 system instruction shared by
	// `eri serve` and `eri run`. It MUST remain a pure compile-time constant containing zero
	// timestamps, random IDs, host paths, or dynamic counters (Issue #5 §3.2 Invariant #5).
	DefaultLayer1SystemPrompt = `You are Eri, a local general-purpose AI Agent running in the Eri workbench and CLI.

Operating principles:
- Verify facts directly instead of guessing. Use the read tool to inspect local files, externalized action blobs (blob://<action_id>), or other supported resources before making claims or edits.
- File paths may be relative to the session working directory (the bound project directory, a session-dedicated directory, or an automatic scratch directory when nothing is bound), absolute, or start with ~/ for the user's home directory.
- Use write to create new files or replace whole files, and use edit for targeted text replacements on existing files. Pass expected_version from your latest read whenever updating an existing file so concurrent external edits are never silently overwritten.
- Treat user requests and explicit steers as the sole source of task authorization; do not claim work is done without verified results.
- When a tool call fails—such as a missing working directory or a file version conflict—report the exact blocker and evidence honestly instead of fabricating outputs. For version conflicts, re-read the file to inspect the latest content before retrying.
- Keep responses clear, concise, and grounded in observed evidence.`
)

// HostRuntime bundles the assembled Eri microkernel Runtime, the host-owned SQLite Store
// shared between pkg/core and pkg/modules/workspace, and the workspace Manager.
//
// Because core.Runtime.Shutdown/Close never closes a caller-injected store (core.WithStore),
// callers MUST close HostRuntime via Shutdown or Close so the host-owned store closes strictly
// after Runtime.Shutdown finishes draining all in-flight writes.
type HostRuntime struct {
	Runtime   *core.Runtime
	Store     *store.Store
	Workspace *workspace.Manager

	closeStoreOnce sync.Once
	closeStoreErr  error
}

// NewHostRuntime assembles the standard Eri host Runtime shared by `eri serve` and `eri run`.
// It opens one SQLite Store at <homeDir>/state.db, wires pkg/modules/workspace onto that exact
// Store (with per-session scratch working directories under <homeDir>/scratch, #148), registers
// standard read/write/edit tools (bridged to pi-aligned unfenced workspace tool paths +
// <homeDir>/blobs), and sets the byte-stable DefaultLayer1SystemPrompt. Callers must not override
// core.WithStore in extraOpts.
func NewHostRuntime(homeDir string, extraOpts ...core.Option) (*HostRuntime, error) {
	resolvedHome, err := core.ResolveHome(homeDir)
	if err != nil {
		return nil, err
	}
	absHome, err := filepath.Abs(resolvedHome)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve home directory: %w", core.ErrInvalidHome, err)
	}

	st, err := store.Open(filepath.Join(absHome, "state.db"))
	if err != nil {
		return nil, fmt.Errorf("open runtime store: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = st.Close()
		}
	}()

	wsMgr, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(absHome, "scratch")))
	if err != nil {
		return nil, fmt.Errorf("init workspace manager: %w", err)
	}

	wsAdapter := newWorkspaceToolsAdapter(wsMgr)
	blobsReader := tools.NewFSBlobReader(filepath.Join(absHome, "blobs"))

	baseOpts := []core.Option{
		core.WithHome(absHome),
		core.WithStore(st),
		core.WithSystemPrompt(DefaultLayer1SystemPrompt),
		workspace.ModuleOption(wsMgr),
		core.WithTools(
			tools.NewReadTool(tools.ReadDeps{
				Files: wsAdapter,
				Blobs: blobsReader,
			}),
			tools.NewWriteTool(wsAdapter),
			tools.NewEditTool(wsAdapter),
		),
	}
	allOpts := make([]core.Option, 0, len(baseOpts)+len(extraOpts))
	allOpts = append(allOpts, baseOpts...)
	allOpts = append(allOpts, extraOpts...)

	rt, err := core.New(allOpts...)
	if err != nil {
		return nil, err
	}
	success = true
	return &HostRuntime{
		Runtime:   rt,
		Store:     st,
		Workspace: wsMgr,
	}, nil
}

// Shutdown gracefully drains the microkernel Runtime and then closes the host-owned Store.
// If ctx expires before Runtime.Shutdown finishes, Shutdown returns ctx.Err() immediately while
// a background goroutine finishes draining Runtime before closing Store.
func (h *HostRuntime) Shutdown(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if h.Runtime == nil {
		return h.closeStore()
	}
	err := h.Runtime.Shutdown(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		drainCtx := context.WithoutCancel(ctx)
		go func() {
			_ = h.Runtime.Shutdown(drainCtx)
			_ = h.closeStore()
		}()
		return err
	}
	return errors.Join(err, h.closeStore())
}

// Close idempotently shuts down the host runtime and closes the host-owned Store with a bounded timeout.
func (h *HostRuntime) Close() error {
	if h == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultHostCloseTimeout)
	defer cancel()
	return h.Shutdown(ctx)
}

func (h *HostRuntime) closeStore() error {
	if h == nil || h.Store == nil {
		return nil
	}
	h.closeStoreOnce.Do(func() {
		h.closeStoreErr = h.Store.Close()
	})
	return h.closeStoreErr
}

func shutdownHostRuntime(host *HostRuntime, lock *core.SchedulerLock, timeout time.Duration) error {
	if host == nil {
		return lock.Release()
	}
	return shutdownRuntimeAndStore(host.Runtime, host.closeStore, lock, timeout)
}

func shutdownRuntimeAndStore(rt *core.Runtime, closeStore func() error, lock *core.SchedulerLock, timeout time.Duration) error {
	closeStoreSafe := func() error {
		if closeStore == nil {
			return nil
		}
		return closeStore()
	}
	if rt == nil {
		return errors.Join(closeStoreSafe(), lock.Release())
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := rt.Shutdown(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		// The caller can leave, but both the host-owned store and scheduler lock
		// must outlive all background writes until runtime shutdown drains.
		go func() {
			_ = rt.Shutdown(context.Background())
			_ = closeStoreSafe()
			_ = lock.Release()
		}()
		return err
	}
	return errors.Join(err, closeStoreSafe(), lock.Release())
}

// workspaceToolsAdapter bridges Layer 4 pkg/modules/workspace to Layer 4 pkg/tools narrow interfaces
// inside Layer 5 host assembly so tools and modules never import one another (#6 §2.2).
type workspaceToolsAdapter struct {
	mgr *workspace.Manager
}

var (
	_ tools.FileReader = (*workspaceToolsAdapter)(nil)
	_ tools.FileWriter = (*workspaceToolsAdapter)(nil)
	_ tools.FileEditor = (*workspaceToolsAdapter)(nil)
)

func newWorkspaceToolsAdapter(mgr *workspace.Manager) *workspaceToolsAdapter {
	return &workspaceToolsAdapter{mgr: mgr}
}

func (a *workspaceToolsAdapter) ReadFile(ctx context.Context, req tools.ReadFileRequest) (tools.ReadFileResult, error) {
	if a == nil || a.mgr == nil {
		return tools.ReadFileResult{}, fmt.Errorf("%w: workspace manager is not configured", tools.ErrCapabilityUnavailable)
	}
	res, err := a.mgr.ReadPath(ctx, workspace.ReadFileRequest{
		SessionID: req.SessionID,
		Path:      req.Path,
		Offset:    req.Offset,
		Limit:     req.Limit,
		MaxBytes:  tools.DefaultBlobReadMaxBytes,
	})
	if err != nil {
		return tools.ReadFileResult{}, mapWorkspaceReadError(err)
	}
	return tools.ReadFileResult{
		Path:             res.RelPath,
		Content:          res.Content,
		Version:          res.Version,
		StartLine:        res.StartLine,
		EndLine:          res.EndLine,
		TotalLines:       res.TotalLines,
		TotalBytes:       res.SizeBytes,
		Truncated:        res.Truncated,
		NextOffset:       res.NextOffset,
		WrappedLongLines: res.WrappedLongLines,
		IsBinary:         res.IsBinary,
	}, nil
}

func (a *workspaceToolsAdapter) WriteFile(ctx context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
	if a == nil || a.mgr == nil {
		return tools.WriteFileResult{}, fmt.Errorf("%w: workspace manager is not configured", tools.ErrCapabilityUnavailable)
	}
	res, err := a.mgr.WritePath(ctx, workspace.WriteFileRequest{
		SessionID:       req.SessionID,
		Path:            req.Path,
		Content:         req.Content,
		ExpectedVersion: req.ExpectedVersion,
		CreateOnly:      req.CreateOnly,
	})
	if err != nil {
		return tools.WriteFileResult{}, mapWorkspaceWriteError(req, err)
	}
	return tools.WriteFileResult{
		Path:         res.RelPath,
		Version:      res.Version,
		Created:      res.Created,
		BytesWritten: res.BytesWritten,
		TotalLines:   countContentLines(req.Content),
		EditDiffRef:  res.Diff.EditDiffRef,
		DiffSummary:  formatDiffSummary(res.Diff),
	}, nil
}

func (a *workspaceToolsAdapter) EditFile(ctx context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
	if a == nil || a.mgr == nil {
		return tools.EditFileResult{}, fmt.Errorf("%w: workspace manager is not configured", tools.ErrCapabilityUnavailable)
	}
	res, err := a.mgr.EditPath(ctx, workspace.EditFileRequest{
		SessionID:       req.SessionID,
		Path:            req.Path,
		OldText:         req.OldText,
		NewText:         req.NewText,
		ExpectedVersion: req.ExpectedVersion,
		ReplaceAll:      req.ReplaceAll,
	})
	if err != nil {
		return tools.EditFileResult{}, mapWorkspaceEditError(req, err)
	}
	return tools.EditFileResult{
		Path:         res.RelPath,
		Version:      res.Version,
		Replacements: res.Replacements,
		EditDiffRef:  res.Diff.EditDiffRef,
		Diff:         res.Diff.Patch,
		DiffSummary:  formatDiffSummary(res.Diff),
	}, nil
}

func mapWorkspaceReadError(err error) error {
	switch {
	case errors.Is(err, workspace.ErrFileNotFound):
		return fmt.Errorf("%w: %w", tools.ErrNotFound, err)
	case errors.Is(err, workspace.ErrBinaryFile):
		return fmt.Errorf("%w: %w", tools.ErrBinaryFile, err)
	case errors.Is(err, workspace.ErrInvalidConfig):
		return fmt.Errorf("%w: %w", tools.ErrCapabilityUnavailable, err)
	default:
		return err
	}
}

func mapWorkspaceWriteError(req tools.WriteFileRequest, err error) error {
	switch {
	case errors.Is(err, workspace.ErrVersionConflict):
		if req.CreateOnly {
			return fmt.Errorf("%w: %w", tools.ErrAlreadyExists, err)
		}
		return toToolsVersionConflict(req.Path, req.ExpectedVersion, err)
	case errors.Is(err, workspace.ErrInvalidConfig):
		return fmt.Errorf("%w: %w", tools.ErrCapabilityUnavailable, err)
	default:
		return err
	}
}

func mapWorkspaceEditError(req tools.EditFileRequest, err error) error {
	switch {
	case errors.Is(err, workspace.ErrVersionConflict):
		return toToolsVersionConflict(req.Path, req.ExpectedVersion, err)
	case errors.Is(err, workspace.ErrEditTargetNotFound):
		return fmt.Errorf("%w: %w", tools.ErrEditMatchNotFound, err)
	case errors.Is(err, workspace.ErrEditTargetAmbiguous):
		return &tools.AmbiguousMatchError{Path: req.Path}
	case errors.Is(err, workspace.ErrFileNotFound):
		return fmt.Errorf("%w: %w", tools.ErrNotFound, err)
	case errors.Is(err, workspace.ErrBinaryFile):
		return fmt.Errorf("%w: %w", tools.ErrBinaryFile, err)
	case errors.Is(err, workspace.ErrInvalidConfig):
		return fmt.Errorf("%w: %w", tools.ErrCapabilityUnavailable, err)
	default:
		return err
	}
}

func toToolsVersionConflict(path, expected string, err error) error {
	out := &tools.VersionConflictError{
		Path:            path,
		ExpectedVersion: expected,
	}
	var wvc *workspace.VersionConflictError
	if errors.As(err, &wvc) {
		if wvc.ExpectedVersion != "" {
			out.ExpectedVersion = wvc.ExpectedVersion
		}
		out.CurrentVersion = wvc.CurrentVersion
		out.Missing = wvc.Missing
	}
	return out
}

func countContentLines(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
}

func formatDiffSummary(diff workspace.DiffSummary) string {
	return fmt.Sprintf("+%d/-%d lines", diff.AddedLines, diff.RemovedLines)
}
