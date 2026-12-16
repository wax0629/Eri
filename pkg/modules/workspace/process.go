package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// DefaultForegroundTimeout is the default foreground wait window before a running command
	// automatically detaches into a background task.
	DefaultForegroundTimeout = 15 * time.Second
	// DefaultCommandTimeout is the default total lifetime limit for non-daemon commands.
	DefaultCommandTimeout = 10 * time.Minute
	// DefaultGracefulStopTimeout is the grace period between SIGTERM (or graceful tree stop)
	// and forced termination (SIGKILL / TerminateJobObject).
	DefaultGracefulStopTimeout = 3 * time.Second
	// DefaultMaxOutputBytes is the default per-task bounded ring buffer size (4 MiB).
	DefaultMaxOutputBytes = 4 << 20
	// DefaultOutputLimitBytes is the default per-call incremental output chunk size (64 KiB).
	DefaultOutputLimitBytes = 64 << 10
	// DefaultMaxRetainedTasks is the default cap on retained terminal task records in memory.
	DefaultMaxRetainedTasks = 256

	procTaskIDPrefix       = "tsk"
	procReadBufSize        = 32 * 1024
	procGroupPollInterval  = 50 * time.Millisecond
	procPostKillDrainWait  = 150 * time.Millisecond
	procPostKillDoneWait   = 2 * time.Second
	procPostCancelDoneWait = 500 * time.Millisecond
)

var (
	// ErrTaskNotFound indicates no managed process task exists with the requested task ID.
	ErrTaskNotFound = fmt.Errorf("%w: process task not found", store.ErrNotFound)
	// ErrTaskNotRunning indicates a write or running-only operation targeted a finished task.
	ErrTaskNotRunning = errors.New("workspace: process task is not running")
	// ErrCommandInvalid indicates a command execution request is missing required fields or malformed.
	ErrCommandInvalid = fmt.Errorf("%w: invalid command request", ErrInvalidInput)
	// ErrProcessManagerClosed indicates the ProcessManager has been closed and rejects new commands.
	ErrProcessManagerClosed = errors.New("workspace: process manager is closed")
)

// TaskStatus describes the lifecycle state of a managed command/background process task.
type TaskStatus string

const (
	// TaskStatusRunning indicates the command process group is still running.
	TaskStatusRunning TaskStatus = "running"
	// TaskStatusExited indicates the command finished normally with exit code 0.
	TaskStatusExited TaskStatus = "exited"
	// TaskStatusFailed indicates the command exited with a non-zero exit code or execution error.
	TaskStatusFailed TaskStatus = "failed"
	// TaskStatusStopped indicates the command was terminated via StopTask, cancellation, or reaping.
	TaskStatusStopped TaskStatus = "stopped"
	// TaskStatusTimedOut indicates the command exceeded its configured total Timeout and was terminated.
	TaskStatusTimedOut TaskStatus = "timed_out"
)

// IsValid reports whether s is a recognized TaskStatus value.
func (s TaskStatus) IsValid() bool {
	switch s {
	case TaskStatusRunning, TaskStatusExited, TaskStatusFailed, TaskStatusStopped, TaskStatusTimedOut:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a finished, non-running lifecycle state.
func (s TaskStatus) IsTerminal() bool {
	return s != TaskStatusRunning && s.IsValid()
}

// CommandRequest configures a shell command execution managed by ProcessManager.
type CommandRequest struct {
	SessionID         string        `json:"session_id"`
	RunID             string        `json:"run_id,omitempty"`
	ActionID          string        `json:"action_id,omitempty"`
	Command           string        `json:"command"`
	Cwd               string        `json:"cwd,omitempty"`
	Env               []string      `json:"env,omitempty"`
	ForegroundTimeout time.Duration `json:"foreground_timeout,omitempty"`
	Timeout           time.Duration `json:"timeout,omitempty"`
	Daemon            bool          `json:"daemon,omitempty"`
}

// CommandResult reports either a synchronously completed command or an automatically backgrounded task.
type CommandResult struct {
	TaskID       string     `json:"task_id"`
	SessionID    string     `json:"session_id"`
	RunID        string     `json:"run_id,omitempty"`
	ActionID     string     `json:"action_id,omitempty"`
	Command      string     `json:"command"`
	Cwd          string     `json:"cwd"`
	Status       TaskStatus `json:"status"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	Output       string     `json:"output"`
	OutputOffset int64      `json:"output_offset"`
	NextOffset   int64      `json:"next_offset"`
	TotalBytes   int64      `json:"total_bytes"`
	Truncated    bool       `json:"truncated"`
	DurationMs   int64      `json:"duration_ms"`
	Backgrounded bool       `json:"backgrounded"`
	Daemon       bool       `json:"daemon"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// TaskSnapshot is an immutable point-in-time view of a managed process task.
type TaskSnapshot struct {
	TaskID      string     `json:"task_id"`
	SessionID   string     `json:"session_id"`
	RunID       string     `json:"run_id,omitempty"`
	ActionID    string     `json:"action_id,omitempty"`
	Command     string     `json:"command"`
	Cwd         string     `json:"cwd"`
	Status      TaskStatus `json:"status"`
	Daemon      bool       `json:"daemon"`
	PID         int        `json:"pid,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	OutputBytes int64      `json:"output_bytes"`
	DurationMs  int64      `json:"duration_ms"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// Clone returns a deep value copy of s with independent pointer fields.
func (s TaskSnapshot) Clone() TaskSnapshot {
	cp := s
	if s.ExitCode != nil {
		v := *s.ExitCode
		cp.ExitCode = &v
	}
	if s.FinishedAt != nil {
		t := *s.FinishedAt
		cp.FinishedAt = &t
	}
	return cp
}

// TaskListFilter filters tasks returned by ProcessManager.ListTasks.
type TaskListFilter struct {
	SessionID       string
	RunID           string
	IncludeFinished bool
}

// TaskOutputRequest configures an incremental byte-offset output read for a task.
type TaskOutputRequest struct {
	TaskID     string
	Offset     int64 // 0-based byte offset in the logical output stream (must be >= 0).
	LimitBytes int   // Target maximum bytes to return (0 uses ProcessManager default; < 0 rejected). When smaller than the next full UTF-8 rune, at least 1 complete rune (up to 4 bytes) is returned to guarantee forward cursor progress.
}

// TaskOutputResult holds a UTF-8 boundary-safe output slice and cursor metadata.
type TaskOutputResult struct {
	TaskID     string     `json:"task_id"`
	Status     TaskStatus `json:"status"`
	Output     string     `json:"output"`
	Offset     int64      `json:"offset"`
	NextOffset int64      `json:"next_offset"`
	TotalBytes int64      `json:"total_bytes"`
	EOF        bool       `json:"eof"`
	Truncated  bool       `json:"truncated"`
}

type procConfig struct {
	shellBin                string
	shellArgs               []string
	defaultForeground       time.Duration
	defaultTimeout          time.Duration
	gracefulStopTimeout     time.Duration
	maxOutputBytes          int
	defaultOutputLimitBytes int
	maxRetainedTasks        int
	onTaskChange            func(TaskSnapshot)
}

// ProcessOption configures a ProcessManager instance.
type ProcessOption func(*procConfig) error

// WithOnTaskChange registers an optional callback invoked when a task starts or reaches a terminal state.
// Callbacks are always executed outside internal ProcessManager locks and in per-task lifecycle order
// (running before terminal).
func WithOnTaskChange(fn func(TaskSnapshot)) ProcessOption {
	return func(cfg *procConfig) error {
		cfg.onTaskChange = fn
		return nil
	}
}

// WithProcessShell overrides the platform default shell executable and prefix arguments
// (default on Unix: /bin/sh -c; default on Windows: %COMSPEC% /C or cmd.exe /C).
func WithProcessShell(bin string, args ...string) ProcessOption {
	copiedArgs := slices.Clone(args)
	return func(cfg *procConfig) error {
		trimmed := strings.TrimSpace(bin)
		if trimmed == "" || strings.ContainsAny(bin, "\x00\r\n") {
			return fmt.Errorf("%w: shell executable must be a non-empty path", ErrInvalidConfig)
		}
		for _, a := range copiedArgs {
			if strings.ContainsRune(a, '\x00') {
				return fmt.Errorf("%w: shell argument contains NUL byte", ErrInvalidConfig)
			}
		}
		cfg.shellBin = trimmed
		cfg.shellArgs = copiedArgs
		return nil
	}
}

// WithDefaultForegroundTimeout sets the default foreground wait duration before auto-backgrounding.
func WithDefaultForegroundTimeout(d time.Duration) ProcessOption {
	return func(cfg *procConfig) error {
		if d <= 0 {
			return fmt.Errorf("%w: default foreground timeout must be > 0, got %s", ErrInvalidConfig, d)
		}
		cfg.defaultForeground = d
		return nil
	}
}

// WithDefaultCommandTimeout sets the default total execution timeout for non-daemon commands.
func WithDefaultCommandTimeout(d time.Duration) ProcessOption {
	return func(cfg *procConfig) error {
		if d <= 0 {
			return fmt.Errorf("%w: default command timeout must be > 0, got %s", ErrInvalidConfig, d)
		}
		cfg.defaultTimeout = d
		return nil
	}
}

// WithGracefulStopTimeout sets the grace window between graceful termination and forced kill.
func WithGracefulStopTimeout(d time.Duration) ProcessOption {
	return func(cfg *procConfig) error {
		if d <= 0 {
			return fmt.Errorf("%w: graceful stop timeout must be > 0, got %s", ErrInvalidConfig, d)
		}
		cfg.gracefulStopTimeout = d
		return nil
	}
}

// WithMaxOutputBytes sets the maximum retained output bytes per task in the bounded ring buffer.
func WithMaxOutputBytes(n int) ProcessOption {
	return func(cfg *procConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: max output bytes must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.maxOutputBytes = n
		return nil
	}
}

// WithDefaultOutputLimitBytes sets the default per-call byte limit used by ReadTaskOutput and
// initial CommandResult snapshots when LimitBytes is 0.
func WithDefaultOutputLimitBytes(n int) ProcessOption {
	return func(cfg *procConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: default output limit bytes must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.defaultOutputLimitBytes = n
		return nil
	}
}

// WithMaxRetainedTasks sets the maximum number of finished tasks retained in memory for inspection.
// Running tasks are never evicted.
func WithMaxRetainedTasks(n int) ProcessOption {
	return func(cfg *procConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: max retained tasks must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.maxRetainedTasks = n
		return nil
	}
}

// ProcessReaperOption wires pm.Close into core.Runtime shutdown Step 2 via core.WithSubprocessReaper
// so all running managed process groups (including daemons and grandchildren) are terminated on shutdown.
func ProcessReaperOption(pm *ProcessManager) core.Option {
	return func(cfg *core.Config) error {
		if pm == nil {
			return fmt.Errorf("%w: process manager is nil", ErrInvalidConfig)
		}
		return core.WithSubprocessReaper(pm.Close)(cfg)
	}
}

// ProcessManager executes local commands using workspace session working-directory resolution,
// handles foreground-to-background detachment, captures bounded output with UTF-8 safe cursors,
// supports interactive stdin writes, and reaps entire process groups by Run, Session, or Shutdown.
type ProcessManager struct {
	mgr                     *Manager
	shellBin                string
	shellArgs               []string
	defaultForeground       time.Duration
	defaultTimeout          time.Duration
	gracefulStopTimeout     time.Duration
	maxOutputBytes          int
	defaultOutputLimitBytes int
	maxRetainedTasks        int
	onTaskChange            func(TaskSnapshot)

	// lifecycleMu serializes Close() against new process starts (RunCommand holds RLock during start+register).
	lifecycleMu sync.RWMutex
	closed      bool

	mu            sync.Mutex
	seq           uint64
	tasks         map[string]*procTask
	finishedOrder []string
}

// NewProcessManager constructs a concurrency-safe ProcessManager backed by workspace Manager mgr.
func NewProcessManager(mgr *Manager, opts ...ProcessOption) (*ProcessManager, error) {
	if err := mgr.requireReady(); err != nil {
		return nil, err
	}
	defaultBin, defaultArgs := procDefaultShell()
	cfg := procConfig{
		shellBin:                defaultBin,
		shellArgs:               defaultArgs,
		defaultForeground:       DefaultForegroundTimeout,
		defaultTimeout:          DefaultCommandTimeout,
		gracefulStopTimeout:     DefaultGracefulStopTimeout,
		maxOutputBytes:          DefaultMaxOutputBytes,
		defaultOutputLimitBytes: DefaultOutputLimitBytes,
		maxRetainedTasks:        DefaultMaxRetainedTasks,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	return &ProcessManager{
		mgr:                     mgr,
		shellBin:                cfg.shellBin,
		shellArgs:               slices.Clone(cfg.shellArgs),
		defaultForeground:       cfg.defaultForeground,
		defaultTimeout:          cfg.defaultTimeout,
		gracefulStopTimeout:     cfg.gracefulStopTimeout,
		maxOutputBytes:          cfg.maxOutputBytes,
		defaultOutputLimitBytes: cfg.defaultOutputLimitBytes,
		maxRetainedTasks:        cfg.maxRetainedTasks,
		onTaskChange:            cfg.onTaskChange,
		tasks:                   make(map[string]*procTask),
	}, nil
}

// RunCommand starts a command in the session's resolved working directory (or optional Cwd override).
//
// If the command finishes within ForegroundTimeout, RunCommand returns synchronously with the final
// status (exited/failed/timed_out/stopped), exit code, output, and duration. If it is still running
// after ForegroundTimeout, it detaches into a managed background task and returns Backgrounded=true
// with Status="running", TaskID, and output cursor metadata. If ctx is canceled during foreground wait,
// the entire process group is immediately terminated and ctx.Err() is returned.
func (pm *ProcessManager) RunCommand(ctx context.Context, req CommandRequest) (CommandResult, error) {
	if err := pm.procRequireReady(); err != nil {
		return CommandResult{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return CommandResult{}, err
	}
	if err := procValidateCommandRequest(req); err != nil {
		return CommandResult{}, err
	}
	if pm.procIsClosed() {
		return CommandResult{}, ErrProcessManagerClosed
	}

	cwd, err := pm.procResolveCwd(c, req.SessionID, req.Cwd)
	if err != nil {
		return CommandResult{}, err
	}

	fgTimeout := req.ForegroundTimeout
	if fgTimeout == 0 {
		fgTimeout = pm.defaultForeground
	}
	totalTimeout := req.Timeout
	if totalTimeout == 0 && !req.Daemon {
		totalTimeout = pm.defaultTimeout
	}

	var env []string
	if len(req.Env) > 0 {
		base := os.Environ()
		env = make([]string, 0, len(base)+len(req.Env))
		env = append(env, base...)
		env = append(env, req.Env...)
	}

	task, startSnap, err := pm.procStartTask(req, cwd, env, totalTimeout)
	if err != nil {
		return CommandResult{}, err
	}

	// Deliver initial "running" notification strictly before any terminal notification for this task.
	pm.procNotifyStarted(task, startSnap)

	// Fast path: check whether the task already completed before setting up timers.
	select {
	case <-task.doneCh:
		return pm.procBuildCommandResult(task), nil
	default:
	}

	// Only arm the foreground auto-background timer when totalTimeout will not fire first.
	var fgCh <-chan time.Time
	if totalTimeout == 0 || fgTimeout < totalTimeout {
		fgTimer := time.NewTimer(fgTimeout)
		defer fgTimer.Stop()
		fgCh = fgTimer.C
	}

	select {
	case <-task.doneCh:
		return pm.procBuildCommandResult(task), nil
	case <-fgCh:
		return pm.procBuildCommandResult(task), nil
	case <-c.Done():
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(c), pm.gracefulStopTimeout+time.Second)
		defer cancel()
		_ = task.terminate(stopCtx, TaskStatusStopped, pm.gracefulStopTimeout)
		return CommandResult{}, c.Err()
	}
}

// ListTasks returns snapshots of tasks matching filter in stable creation order.
func (pm *ProcessManager) ListTasks(filter TaskListFilter) []TaskSnapshot {
	if pm == nil {
		return []TaskSnapshot{}
	}

	pm.mu.Lock()
	candidates := make([]*procTask, 0, len(pm.tasks))
	for _, t := range pm.tasks {
		if filter.SessionID != "" && t.sessionID != filter.SessionID {
			continue
		}
		if filter.RunID != "" && t.runID != filter.RunID {
			continue
		}
		candidates = append(candidates, t)
	}
	pm.mu.Unlock()

	slices.SortFunc(candidates, func(a, b *procTask) int {
		if d := cmp.Compare(a.seq, b.seq); d != 0 {
			return d
		}
		return cmp.Compare(a.id, b.id)
	})

	out := make([]TaskSnapshot, 0, len(candidates))
	for _, t := range candidates {
		snap := t.snapshot()
		if !filter.IncludeFinished && snap.Status.IsTerminal() {
			continue
		}
		out = append(out, snap)
	}
	return out
}

// GetTask returns the current snapshot of taskID, or ErrTaskNotFound if absent.
func (pm *ProcessManager) GetTask(taskID string) (TaskSnapshot, error) {
	if err := pm.procRequireReady(); err != nil {
		return TaskSnapshot{}, err
	}
	t, err := pm.procLookupTask(taskID)
	if err != nil {
		return TaskSnapshot{}, err
	}
	return t.snapshot(), nil
}

// ReadTaskOutput incrementally reads captured stdout/stderr bytes for a task from a byte offset
// with UTF-8 boundary safety and bounded ring-buffer metadata.
func (pm *ProcessManager) ReadTaskOutput(req TaskOutputRequest) (TaskOutputResult, error) {
	if err := pm.procRequireReady(); err != nil {
		return TaskOutputResult{}, err
	}
	if req.Offset < 0 {
		return TaskOutputResult{}, fmt.Errorf("%w: offset must be >= 0, got %d", ErrInvalidInput, req.Offset)
	}
	if req.LimitBytes < 0 {
		return TaskOutputResult{}, fmt.Errorf("%w: limit_bytes must be >= 0, got %d", ErrInvalidInput, req.LimitBytes)
	}
	limit := req.LimitBytes
	if limit == 0 {
		limit = pm.defaultOutputLimitBytes
	}

	t, err := pm.procLookupTask(req.TaskID)
	if err != nil {
		return TaskOutputResult{}, err
	}
	return t.readOutput(req.Offset, limit), nil
}

// WriteTaskInput writes data to a running task's stdin pipe.
// Returns ErrTaskNotFound if unknown or ErrTaskNotRunning if the task is no longer running.
func (pm *ProcessManager) WriteTaskInput(ctx context.Context, taskID, data string) error {
	if err := pm.procRequireReady(); err != nil {
		return err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return err
	}
	t, err := pm.procLookupTask(taskID)
	if err != nil {
		return err
	}
	return t.writeInput(c, data)
}

// StopTask gracefully terminates the task's entire process group and marks it stopped.
// If the task has already reached a terminal state, StopTask returns its current snapshot idempotently.
func (pm *ProcessManager) StopTask(ctx context.Context, taskID string) (TaskSnapshot, error) {
	if err := pm.procRequireReady(); err != nil {
		return TaskSnapshot{}, err
	}
	t, err := pm.procLookupTask(taskID)
	if err != nil {
		return TaskSnapshot{}, err
	}
	if err := t.terminate(ctxOrBG(ctx), TaskStatusStopped, pm.gracefulStopTimeout); err != nil {
		return t.snapshot(), err
	}
	return t.snapshot(), nil
}

// ReapRunNonDaemons terminates all currently running non-daemon tasks belonging to runID,
// preserving any Daemon==true tasks started by the same Run (#5 §2.3 M5).
func (pm *ProcessManager) ReapRunNonDaemons(ctx context.Context, runID string) error {
	if err := pm.procRequireReady(); err != nil {
		return err
	}
	if err := validateEntityID("run_id", runID); err != nil {
		return err
	}
	targets := pm.procMatchingRunningTasks(func(t *procTask) bool {
		return t.runID == runID && !t.daemon
	})
	return pm.procReapTasks(ctxOrBG(ctx), targets)
}

// ReapSession terminates all currently running tasks belonging to sessionID, including
// Daemon==true tasks (invoked when a session is archived, #5 §2.3 M5).
func (pm *ProcessManager) ReapSession(ctx context.Context, sessionID string) error {
	if err := pm.procRequireReady(); err != nil {
		return err
	}
	if err := validateEntityID("session_id", sessionID); err != nil {
		return err
	}
	targets := pm.procMatchingRunningTasks(func(t *procTask) bool {
		return t.sessionID == sessionID
	})
	return pm.procReapTasks(ctxOrBG(ctx), targets)
}

// Close idempotently prevents new commands from starting and terminates all running process groups
// across all sessions (including daemons).
func (pm *ProcessManager) Close(ctx context.Context) error {
	if pm == nil {
		return nil
	}
	pm.lifecycleMu.Lock()
	pm.closed = true
	pm.lifecycleMu.Unlock()

	targets := pm.procMatchingRunningTasks(func(*procTask) bool { return true })
	return pm.procReapTasks(ctxOrBG(ctx), targets)
}

func (pm *ProcessManager) procRequireReady() error {
	if pm == nil || pm.mgr == nil {
		return fmt.Errorf("%w: process manager is nil", ErrInvalidConfig)
	}
	return pm.mgr.requireReady()
}

func (pm *ProcessManager) procIsClosed() bool {
	pm.lifecycleMu.RLock()
	closed := pm.closed
	pm.lifecycleMu.RUnlock()
	return closed
}

func (pm *ProcessManager) procLookupTask(taskID string) (*procTask, error) {
	if err := validateEntityID("task_id", taskID); err != nil {
		return nil, err
	}
	pm.mu.Lock()
	t := pm.tasks[taskID]
	pm.mu.Unlock()
	if t == nil {
		return nil, fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)
	}
	return t, nil
}

func (pm *ProcessManager) procMatchingRunningTasks(match func(*procTask) bool) []*procTask {
	pm.mu.Lock()
	var targets []*procTask
	for _, t := range pm.tasks {
		if match(t) && !t.isDone() {
			targets = append(targets, t)
		}
	}
	pm.mu.Unlock()
	return targets
}

func (pm *ProcessManager) procReapTasks(ctx context.Context, targets []*procTask) error {
	if len(targets) == 0 {
		return nil
	}
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, task *procTask) {
			defer wg.Done()
			errs[idx] = task.terminate(ctx, TaskStatusStopped, pm.gracefulStopTimeout)
		}(i, t)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (pm *ProcessManager) procResolveCwd(ctx context.Context, sessionID, rawCwd string) (string, error) {
	if rawCwd == "" {
		resolved, err := pm.mgr.ResolveSessionWorkspace(ctx, sessionID)
		if err != nil {
			return "", err
		}
		return resolved.RootPath, nil
	}

	var target string
	switch {
	case isHomeRelative(rawCwd):
		home, err := pm.mgr.homeDir()
		if err != nil {
			return "", err
		}
		rest := strings.ReplaceAll(rawCwd[1:], `\`, "/")
		trimmedRest := strings.TrimLeft(rest, "/")
		if trimmedRest == "" {
			target = home
		} else {
			cleaned := path.Clean(trimmedRest)
			if cleaned == "." || cleaned == "" {
				target = home
			} else {
				target = filepath.Join(home, filepath.FromSlash(cleaned))
			}
		}
	default:
		isAbs := filepath.IsAbs(rawCwd)
		if err := validateHostPlatformPath(rawCwd, filepath.Separator, isAbs); err != nil {
			return "", fmt.Errorf("%w: %w", ErrCommandInvalid, err)
		}
		if isAbs {
			target = filepath.Clean(rawCwd)
		} else {
			resolved, err := pm.mgr.ResolveSessionWorkspace(ctx, sessionID)
			if err != nil {
				return "", err
			}
			target = filepath.Clean(filepath.Join(resolved.RootPath, filepath.FromSlash(rawCwd)))
		}
	}

	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: cwd %q: %w", ErrFileNotFound, rawCwd, err)
		}
		return "", fmt.Errorf("%w: cwd %q: %w", ErrWorkspaceMissing, rawCwd, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: cwd %q is not a directory", ErrNotDirectory, rawCwd)
	}
	return target, nil
}

func (pm *ProcessManager) procStartTask(
	req CommandRequest,
	cwd string,
	env []string,
	totalTimeout time.Duration,
) (*procTask, TaskSnapshot, error) {
	pm.lifecycleMu.RLock()
	defer pm.lifecycleMu.RUnlock()

	if pm.closed {
		return nil, TaskSnapshot{}, ErrProcessManagerClosed
	}

	taskID, err := store.NewID(procTaskIDPrefix)
	if err != nil {
		return nil, TaskSnapshot{}, fmt.Errorf("generate task id: %w", err)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, TaskSnapshot{}, fmt.Errorf("create stdin pipe: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, TaskSnapshot{}, fmt.Errorf("create output pipe: %w", err)
	}

	cmd := procPrepareCmd(pm.shellBin, pm.shellArgs, req.Command, cwd, env)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = outW

	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, TaskSnapshot{}, fmt.Errorf("start command: %w", err)
	}

	// Close child-owned pipe ends immediately in the parent so EOF detection works accurately.
	_ = inR.Close()
	_ = outW.Close()

	platform := procAttachPlatform(cmd)
	now := time.Now().UTC()

	pm.mu.Lock()
	pm.seq++
	seq := pm.seq
	task := &procTask{
		id:            taskID,
		seq:           seq,
		sessionID:     req.SessionID,
		runID:         req.RunID,
		actionID:      req.ActionID,
		command:       req.Command,
		cwd:           cwd,
		daemon:        req.Daemon,
		pid:           cmd.Process.Pid,
		startedAt:     now,
		status:        TaskStatusRunning,
		output:        procNewRingBuffer(pm.maxOutputBytes),
		stdin:         inW,
		stdinSem:      make(chan struct{}, 1),
		outRead:       outR,
		platform:      platform,
		waitDone:      make(chan struct{}),
		outDone:       make(chan struct{}),
		killDone:      make(chan struct{}),
		doneCh:        make(chan struct{}),
		startNotified: make(chan struct{}),
	}
	startSnap := task.snapshotLocked()
	pm.tasks[task.id] = task
	pm.mu.Unlock()

	go task.procPumpOutput()

	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- cmd.Wait()
		close(task.waitDone)
	}()

	go pm.procSuperviseTask(task, waitErrCh, totalTimeout)

	return task, startSnap, nil
}

func (pm *ProcessManager) procNotifyStarted(task *procTask, snap TaskSnapshot) {
	defer close(task.startNotified)
	pm.procEmitTaskChange(snap)
}

func (pm *ProcessManager) procEmitTaskChange(snap TaskSnapshot) {
	if pm.onTaskChange != nil {
		pm.onTaskChange(snap.Clone())
	}
}

func (pm *ProcessManager) procSuperviseTask(task *procTask, waitErrCh <-chan error, totalTimeout time.Duration) {
	var timeoutCh <-chan time.Time
	if totalTimeout > 0 {
		timer := time.NewTimer(totalTimeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	var waitErr error
	select {
	case waitErr = <-waitErrCh:
	case <-timeoutCh:
		timeoutCh = nil
		task.killForTimeout(pm.gracefulStopTimeout)
		waitErr = <-waitErrCh
	}

	// Wait for the output pump to drain all remaining buffered stdout/stderr bytes.
	if !task.isOutDone() {
		select {
		case <-task.outDone:
		case <-task.killDone:
			procDrainOutOrClose(task.outDone, task.forceCloseOutRead, procPostKillDrainWait)
		case <-timeoutCh:
			timeoutCh = nil
			task.killForTimeout(pm.gracefulStopTimeout)
			procDrainOutOrClose(task.outDone, task.forceCloseOutRead, procPostKillDrainWait)
		}
	}

	// Keep supervising the task while same-group descendants (e.g. background services with
	// redirected stdout/stderr) remain alive after the shell leader exited and pipes closed.
	if !task.isKillDone() && procGroupAlive(task.platform) {
		ticker := time.NewTicker(procGroupPollInterval)
		defer ticker.Stop()
		for !task.isKillDone() && procGroupAlive(task.platform) {
			select {
			case <-task.killDone:
			case <-timeoutCh:
				timeoutCh = nil
				task.killForTimeout(pm.gracefulStopTimeout)
			case <-ticker.C:
			}
		}
	}

	task.closeStdin()
	procReleasePlatform(task.platform)

	finalSnap := task.finalize(waitErr)
	pm.procRecordFinished(task.id)
	close(task.doneCh)

	// Guarantee strict per-task ordering: deliver terminal change only after start notification.
	<-task.startNotified
	pm.procEmitTaskChange(finalSnap)
}

func (pm *ProcessManager) procRecordFinished(taskID string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.finishedOrder = append(pm.finishedOrder, taskID)
	for len(pm.finishedOrder) > pm.maxRetainedTasks {
		evictID := pm.finishedOrder[0]
		pm.finishedOrder = pm.finishedOrder[1:]
		if candidate, ok := pm.tasks[evictID]; ok && candidate.isTerminal() {
			delete(pm.tasks, evictID)
		}
	}
}

func (pm *ProcessManager) procBuildCommandResult(task *procTask) CommandResult {
	snap, out := task.snapshotAndOutput(0, pm.defaultOutputLimitBytes)
	return CommandResult{
		TaskID:       snap.TaskID,
		SessionID:    snap.SessionID,
		RunID:        snap.RunID,
		ActionID:     snap.ActionID,
		Command:      snap.Command,
		Cwd:          snap.Cwd,
		Status:       snap.Status,
		ExitCode:     snap.ExitCode,
		Output:       out.Output,
		OutputOffset: out.Offset,
		NextOffset:   out.NextOffset,
		TotalBytes:   out.TotalBytes,
		Truncated:    out.Truncated,
		DurationMs:   snap.DurationMs,
		Backgrounded: snap.Status == TaskStatusRunning,
		Daemon:       snap.Daemon,
		StartedAt:    snap.StartedAt,
		FinishedAt:   snap.FinishedAt,
		Error:        snap.Error,
	}
}

func procValidateCommandRequest(req CommandRequest) error {
	if err := validateEntityID("session_id", req.SessionID); err != nil {
		return fmt.Errorf("%w: %w", ErrCommandInvalid, err)
	}
	if req.RunID != "" {
		if err := validateEntityID("run_id", req.RunID); err != nil {
			return fmt.Errorf("%w: %w", ErrCommandInvalid, err)
		}
	}
	if req.ActionID != "" {
		if err := validateEntityID("action_id", req.ActionID); err != nil {
			return fmt.Errorf("%w: %w", ErrCommandInvalid, err)
		}
	}
	if strings.TrimSpace(req.Command) == "" || strings.ContainsRune(req.Command, '\x00') {
		return fmt.Errorf("%w: command must be a non-empty string without NUL bytes", ErrCommandInvalid)
	}
	if req.ForegroundTimeout < 0 {
		return fmt.Errorf("%w: foreground_timeout must be >= 0, got %s", ErrCommandInvalid, req.ForegroundTimeout)
	}
	if req.Timeout < 0 {
		return fmt.Errorf("%w: timeout must be >= 0, got %s", ErrCommandInvalid, req.Timeout)
	}
	if req.Cwd != "" && strings.ContainsAny(req.Cwd, "\x00\r\n") {
		return fmt.Errorf("%w: cwd contains forbidden control characters", ErrCommandInvalid)
	}
	for _, kv := range req.Env {
		if strings.ContainsRune(kv, '\x00') {
			return fmt.Errorf("%w: env entry contains NUL byte", ErrCommandInvalid)
		}
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			return fmt.Errorf("%w: env entry %q must use KEY=VALUE format", ErrCommandInvalid, kv)
		}
	}
	return nil
}

type procTask struct {
	id        string
	seq       uint64
	sessionID string
	runID     string
	actionID  string
	command   string
	cwd       string
	daemon    bool
	pid       int
	startedAt time.Time

	mu         sync.Mutex
	status     TaskStatus
	stopIntent TaskStatus
	exitCode   *int
	finishedAt *time.Time
	errMsg     string
	output     procRingBuffer

	stdin          *os.File // immutable after task creation; closed exclusively via stdinCloseOnce
	stdinClosed    atomic.Bool
	stdinCloseOnce sync.Once
	stdinSem       chan struct{} // capacity-1 semaphore serializing stdin writes with ctx cancellation

	outRead      *os.File
	outCloseOnce sync.Once

	platform *procPlatformHandle
	killMu   sync.Mutex

	waitDone      chan struct{}
	outDone       chan struct{}
	killDone      chan struct{}
	killDoneOnce  sync.Once
	doneCh        chan struct{}
	startNotified chan struct{}
}

func (t *procTask) procPumpOutput() {
	defer close(t.outDone)
	defer t.forceCloseOutRead()

	buf := make([]byte, procReadBufSize)
	for {
		n, err := t.outRead.Read(buf)
		if n > 0 {
			t.mu.Lock()
			t.output.write(buf[:n])
			t.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (t *procTask) forceCloseOutRead() {
	t.outCloseOnce.Do(func() {
		if t.outRead != nil {
			_ = t.outRead.Close()
		}
	})
}

func (t *procTask) closeStdin() {
	t.stdinClosed.Store(true)
	t.stdinCloseOnce.Do(func() {
		if t.stdin != nil {
			_ = t.stdin.Close()
		}
	})
}

func (t *procTask) markKillDone() {
	t.killDoneOnce.Do(func() {
		close(t.killDone)
	})
}

func (t *procTask) isDone() bool {
	select {
	case <-t.doneCh:
		return true
	default:
		return false
	}
}

func (t *procTask) isOutDone() bool {
	select {
	case <-t.outDone:
		return true
	default:
		return false
	}
}

func (t *procTask) isWaitDone() bool {
	select {
	case <-t.waitDone:
		return true
	default:
		return false
	}
}

func (t *procTask) isKillDone() bool {
	select {
	case <-t.killDone:
		return true
	default:
		return false
	}
}

func (t *procTask) isTerminal() bool {
	t.mu.Lock()
	term := t.status.IsTerminal()
	t.mu.Unlock()
	return term
}

func (t *procTask) snapshot() TaskSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}

func (t *procTask) snapshotLocked() TaskSnapshot {
	end := time.Now().UTC()
	var finishedCopy *time.Time
	if t.finishedAt != nil {
		end = *t.finishedAt
		ft := *t.finishedAt
		finishedCopy = &ft
	}
	durMs := end.Sub(t.startedAt).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	var exitCopy *int
	if t.exitCode != nil {
		c := *t.exitCode
		exitCopy = &c
	}
	return TaskSnapshot{
		TaskID:      t.id,
		SessionID:   t.sessionID,
		RunID:       t.runID,
		ActionID:    t.actionID,
		Command:     t.command,
		Cwd:         t.cwd,
		Status:      t.status,
		Daemon:      t.daemon,
		PID:         t.pid,
		ExitCode:    exitCopy,
		OutputBytes: t.output.total,
		DurationMs:  durMs,
		StartedAt:   t.startedAt,
		FinishedAt:  finishedCopy,
		Error:       t.errMsg,
	}
}

func (t *procTask) readOutput(offset int64, limit int) TaskOutputResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.readOutputLocked(offset, limit)
}

func (t *procTask) snapshotAndOutput(offset int64, limit int) (TaskSnapshot, TaskOutputResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked(), t.readOutputLocked(offset, limit)
}

func (t *procTask) readOutputLocked(offset int64, limit int) TaskOutputResult {
	running := t.status == TaskStatusRunning
	res := t.output.read(offset, limit, running)
	res.TaskID = t.id
	res.Status = t.status
	return res
}

func (t *procTask) writeInput(ctx context.Context, data string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.isTerminal() || t.stdinClosed.Load() || t.stdin == nil {
		return fmt.Errorf("%w: task %s", ErrTaskNotRunning, t.id)
	}
	if len(data) == 0 {
		return nil
	}

	select {
	case t.stdinSem <- struct{}{}:
	case <-t.doneCh:
		return fmt.Errorf("%w: task %s", ErrTaskNotRunning, t.id)
	case <-ctx.Done():
		return ctx.Err()
	}

	if t.isTerminal() || t.stdinClosed.Load() || t.stdin == nil {
		<-t.stdinSem
		return fmt.Errorf("%w: task %s", ErrTaskNotRunning, t.id)
	}

	if err := procWriteWithContext(ctx, t.stdin, []byte(data), t.stdinSem); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return context.DeadlineExceeded
		}
		if t.isTerminal() || t.stdinClosed.Load() || errors.Is(err, os.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
			return fmt.Errorf("%w: task %s: %w", ErrTaskNotRunning, t.id, err)
		}
		return fmt.Errorf("%w: task %s write stdin: %w", ErrTaskNotRunning, t.id, err)
	}
	return nil
}

func (t *procTask) killForTimeout(grace time.Duration) {
	t.mu.Lock()
	if t.status.IsTerminal() {
		t.mu.Unlock()
		return
	}
	if t.stopIntent == "" {
		t.stopIntent = TaskStatusTimedOut
	}
	t.mu.Unlock()

	t.killMu.Lock()
	defer t.killMu.Unlock()
	if t.isDone() || t.isKillDone() {
		return
	}
	var killErr error
	if !t.isWaitDone() || !t.isOutDone() || procGroupAlive(t.platform) {
		killErr = procKillGroup(context.Background(), t.platform, grace, t.waitDone)
	}
	if killErr == nil {
		t.markKillDone()
	}
}

func (t *procTask) terminate(ctx context.Context, reason TaskStatus, grace time.Duration) error {
	t.mu.Lock()
	if t.status.IsTerminal() {
		t.mu.Unlock()
		return nil
	}
	if t.stopIntent == "" {
		t.stopIntent = reason
	}
	t.mu.Unlock()

	var killErr error
	t.killMu.Lock()
	if !t.isDone() && !t.isKillDone() {
		// Signal the OS process group while the leader, output pipe, or any same-group descendant is live.
		if !t.isWaitDone() || !t.isOutDone() || procGroupAlive(t.platform) {
			killErr = procKillGroup(ctx, t.platform, grace, t.waitDone)
		}
		if killErr == nil {
			t.markKillDone()
		}
	}
	t.killMu.Unlock()

	select {
	case <-t.doneCh:
		return killErr
	default:
	}

	waitTimer := time.NewTimer(procPostKillDoneWait)
	defer waitTimer.Stop()
	select {
	case <-t.doneCh:
		return killErr
	case <-ctx.Done():
		graceTimer := time.NewTimer(procPostCancelDoneWait)
		defer graceTimer.Stop()
		select {
		case <-t.doneCh:
			return killErr
		case <-graceTimer.C:
			if t.isDone() {
				return killErr
			}
			if killErr != nil {
				return errors.Join(killErr, ctx.Err())
			}
			return ctx.Err()
		}
	case <-waitTimer.C:
		if t.isDone() {
			return killErr
		}
		waitErr := fmt.Errorf("workspace: timed out waiting for task %s termination", t.id)
		if killErr != nil {
			return errors.Join(killErr, waitErr)
		}
		return waitErr
	}
}

func (t *procTask) finalize(waitErr error) TaskSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now().UTC()
	t.finishedAt = &now

	var exitCode *int
	if waitErr == nil {
		c := 0
		exitCode = &c
	} else {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if c := exitErr.ExitCode(); c >= 0 {
				exitCode = &c
			}
		}
	}
	t.exitCode = exitCode

	switch {
	case t.stopIntent == TaskStatusTimedOut:
		t.status = TaskStatusTimedOut
		if t.errMsg == "" {
			t.errMsg = "command timed out"
		}
	case t.stopIntent == TaskStatusStopped:
		t.status = TaskStatusStopped
	case waitErr == nil:
		t.status = TaskStatusExited
	default:
		t.status = TaskStatusFailed
		t.errMsg = waitErr.Error()
	}

	return t.snapshotLocked()
}

func procDrainOutOrClose(outDone <-chan struct{}, closeOutRead func(), wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-outDone:
		return
	case <-timer.C:
		closeOutRead()
		<-outDone
	}
}

func procWriteWithContext(ctx context.Context, f *os.File, data []byte, sem chan struct{}) error {
	if err := ctx.Err(); err != nil {
		<-sem
		return err
	}

	var dlErr error
	if dl, ok := ctx.Deadline(); ok {
		dlErr = f.SetWriteDeadline(dl)
	} else if ctx.Done() != nil {
		dlErr = f.SetWriteDeadline(time.Time{})
	}

	if errors.Is(dlErr, os.ErrNoDeadline) {
		// Windows anonymous pipes do not support deadlines; isolate the blocking write in a
		// goroutine that holds sem until Write returns (or stdin closes) so later writes cannot
		// interleave while callers still return ctx.Err() promptly.
		writeErrCh := make(chan error, 1)
		go func() {
			_, wErr := f.Write(data)
			<-sem
			writeErrCh <- wErr
		}()
		select {
		case err := <-writeErrCh:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	defer func() { <-sem }()

	done := make(chan struct{})
	var watchWG sync.WaitGroup
	if ctx.Done() != nil {
		watchWG.Add(1)
		go func() {
			defer watchWG.Done()
			select {
			case <-done:
			case <-ctx.Done():
				_ = f.SetWriteDeadline(time.Now())
			}
		}()
	}

	_, err := f.Write(data)
	close(done)
	watchWG.Wait()
	_ = f.SetWriteDeadline(time.Time{})
	return err
}

// procRingBuffer stores the most recent maxBytes of process output while tracking the logical
// monotonic stream offset across writes. It grows lazily to avoid large upfront allocations
// for short commands.
type procRingBuffer struct {
	maxBytes int
	data     []byte
	start    int
	size     int
	total    int64
}

func procNewRingBuffer(maxBytes int) procRingBuffer {
	return procRingBuffer{maxBytes: maxBytes}
}

func (rb *procRingBuffer) write(p []byte) {
	if len(p) == 0 || rb.maxBytes <= 0 {
		return
	}
	rb.total += int64(len(p))

	if len(p) >= rb.maxBytes {
		if len(rb.data) < rb.maxBytes {
			rb.data = make([]byte, rb.maxBytes)
		}
		copy(rb.data, p[len(p)-rb.maxBytes:])
		rb.start = 0
		rb.size = rb.maxBytes
		return
	}

	if rb.start == 0 && rb.size+len(p) <= rb.maxBytes {
		rb.data = append(rb.data, p...)
		rb.size = len(rb.data)
		return
	}

	if len(rb.data) < rb.maxBytes {
		grown := make([]byte, rb.maxBytes)
		copy(grown, rb.data[:rb.size])
		rb.data = grown
		rb.start = 0
	}

	writeIdx := (rb.start + rb.size) % rb.maxBytes
	first := min(len(p), rb.maxBytes-writeIdx)
	copy(rb.data[writeIdx:], p[:first])
	if first < len(p) {
		copy(rb.data[0:], p[first:])
	}

	if overflow := rb.size + len(p) - rb.maxBytes; overflow > 0 {
		rb.start = (rb.start + overflow) % rb.maxBytes
		rb.size = rb.maxBytes
	} else {
		rb.size += len(p)
	}
}

func (rb *procRingBuffer) copyFrom(logicalOffset int64, dst []byte) int {
	if len(dst) == 0 || rb.size == 0 {
		return 0
	}
	dropped := rb.total - int64(rb.size)
	if logicalOffset < dropped || logicalOffset >= rb.total {
		return 0
	}
	rel := int(logicalOffset - dropped)
	avail := rb.size - rel
	n := min(len(dst), avail)
	if n <= 0 {
		return 0
	}

	bufLen := len(rb.data)
	physStart := (rb.start + rel) % bufLen
	first := min(n, bufLen-physStart)
	copy(dst, rb.data[physStart:physStart+first])
	if first < n {
		copy(dst[first:], rb.data[:n-first])
	}
	return n
}

func (rb *procRingBuffer) read(offset int64, limit int, running bool) TaskOutputResult {
	dropped := rb.total - int64(rb.size)
	effOffset := offset
	truncated := false

	if effOffset < dropped {
		effOffset = dropped
		truncated = true
	}
	if effOffset >= rb.total {
		effOffset = rb.total
		return TaskOutputResult{
			Offset:     effOffset,
			NextOffset: effOffset,
			TotalBytes: rb.total,
			EOF:        !running,
			Truncated:  truncated,
		}
	}

	// Skip orphaned leading UTF-8 continuation bytes when offset lands mid-rune
	// (either due to ring-buffer eviction or an arbitrary caller offset).
	if effOffset > 0 {
		var leadBuf [utf8.UTFMax]byte
		leadN := rb.copyFrom(effOffset, leadBuf[:])
		skip := 0
		for skip < leadN && skip < utf8.UTFMax-1 && !utf8.RuneStart(leadBuf[skip]) {
			skip++
		}
		if skip > 0 {
			hasNextStart := skip < leadN && utf8.RuneStart(leadBuf[skip])
			evictedTail := skip == leadN && effOffset == dropped && dropped > 0
			if hasNextStart || evictedTail {
				effOffset += int64(skip)
			}
		}
		if effOffset >= rb.total {
			return TaskOutputResult{
				Offset:     effOffset,
				NextOffset: effOffset,
				TotalBytes: rb.total,
				EOF:        !running,
				Truncated:  truncated,
			}
		}
	}

	avail := rb.total - effOffset
	want := int(min(avail, int64(limit)))
	chunk := make([]byte, want)
	n := rb.copyFrom(effOffset, chunk)
	chunk = chunk[:n]
	moreInBuffer := effOffset+int64(len(chunk)) < rb.total

	// Preserve trailing UTF-8 rune boundaries whenever more bytes exist in the buffer
	// or may still arrive from a running subprocess.
	if len(chunk) > 0 && (moreInBuffer || running) {
		startIdx := max(0, len(chunk)-(utf8.UTFMax-1))
		lastRuneStart := -1
		for i := len(chunk) - 1; i >= startIdx; i-- {
			if utf8.RuneStart(chunk[i]) {
				lastRuneStart = i
				break
			}
		}
		if lastRuneStart >= 0 && !utf8.FullRune(chunk[lastRuneStart:]) {
			switch {
			case lastRuneStart > 0:
				chunk = chunk[:lastRuneStart]
			case moreInBuffer:
				// LimitBytes was smaller than a single multi-byte rune; advance by one full rune
				// so callers always make forward progress without breaking UTF-8.
				var peekBuf [utf8.UTFMax]byte
				peekN := rb.copyFrom(effOffset, peekBuf[:])
				peek := peekBuf[:peekN]
				switch {
				case utf8.FullRune(peek):
					_, runeSize := utf8.DecodeRune(peek)
					chunk = append(chunk[:0], peek[:runeSize]...)
					moreInBuffer = effOffset+int64(len(chunk)) < rb.total
				case running:
					chunk = chunk[:0]
				default:
					chunk = append(chunk[:0], peek...)
					moreInBuffer = effOffset+int64(len(chunk)) < rb.total
				}
			default:
				// Running process flushed only the prefix of a multi-byte rune so far; wait for the rest.
				chunk = chunk[:0]
			}
		}
	}

	nextOffset := effOffset + int64(len(chunk))
	if moreInBuffer {
		truncated = true
	}
	return TaskOutputResult{
		Output:     string(chunk),
		Offset:     effOffset,
		NextOffset: nextOffset,
		TotalBytes: rb.total,
		EOF:        !running && nextOffset >= rb.total,
		Truncated:  truncated,
	}
}
