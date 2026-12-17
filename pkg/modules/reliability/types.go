package reliability

import (
	"context"

	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// DefaultCompletionMaxChecks is the default maximum number of completion-check
	// follow-up prompts injected within a single Run before allowing it to finish.
	DefaultCompletionMaxChecks = 2
	// DefaultCompletionRecentSteps is the default trailing action-step window inspected
	// for unresolved tool errors at Run completion.
	DefaultCompletionRecentSteps = 3
	// DefaultCompletionMaxTrackedRuns bounds the in-memory per-Run state table size so
	// long-lived services do not leak memory when Runs abort or fail before BeforeRunEnd.
	DefaultCompletionMaxTrackedRuns = 1024
)

// RunningTask describes an active background task observed at a Run completion boundary.
// It decouples pkg/modules/reliability from pkg/modules/workspace while carrying the
// ownership and daemon classification needed to decide whether a Run may finish.
type RunningTask struct {
	TaskID    string `json:"task_id"`
	SessionID string `json:"session_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Command   string `json:"command,omitempty"`
	Daemon    bool   `json:"daemon,omitempty"`
}

// RunningTaskInspector provides read-only visibility into active background tasks
// scoped to a Session/Run so CompletionChecker can distinguish required in-flight
// tasks from long-lived daemons without importing pkg/modules/workspace.
type RunningTaskInspector interface {
	ListRunningTasks(ctx context.Context, sessionID, runID string) ([]RunningTask, error)
}

// RunningTaskInspectorFunc adapts an ordinary function to RunningTaskInspector.
type RunningTaskInspectorFunc func(ctx context.Context, sessionID, runID string) ([]RunningTask, error)

// ListRunningTasks invokes f(ctx, sessionID, runID).
func (f RunningTaskInspectorFunc) ListRunningTasks(ctx context.Context, sessionID, runID string) ([]RunningTask, error) {
	return f(ctx, sessionID, runID)
}

// CompletionGapKind classifies a concrete gap detected before a Run ends.
type CompletionGapKind string

const (
	// CompletionGapRunningTask indicates a required non-daemon background task is still running.
	CompletionGapRunningTask CompletionGapKind = "running_task"
	// CompletionGapUnresolvedActionError indicates a recent authorized tool action returned
	// an error without a subsequent successful follow-up action.
	CompletionGapUnresolvedActionError CompletionGapKind = "unresolved_action_error"
	// CompletionGapUnfinishedText indicates the assistant's closing text explicitly lists
	// actionable unfinished items without declaring an external blocker.
	CompletionGapUnfinishedText CompletionGapKind = "unfinished_text"
)

// IsValid reports whether k is a supported CompletionGapKind.
func (k CompletionGapKind) IsValid() bool {
	switch k {
	case CompletionGapRunningTask, CompletionGapUnresolvedActionError, CompletionGapUnfinishedText:
		return true
	default:
		return false
	}
}

// CompletionGap captures a single concrete gap blocking premature Run completion.
type CompletionGap struct {
	Kind     CompletionGapKind `json:"kind"`
	Key      string            `json:"key"`
	Summary  string            `json:"summary"`
	Evidence string            `json:"evidence,omitempty"`
}

// CompletionCheckResult records the structured pure-rule evaluation produced at BeforeRunEnd.
type CompletionCheckResult struct {
	RunID          string          `json:"run_id"`
	StepNo         int             `json:"step_no"`
	Gaps           []CompletionGap `json:"gaps,omitempty"`
	Fingerprint    string          `json:"fingerprint,omitempty"`
	CheckCount     int             `json:"check_count"`
	MaxChecks      int             `json:"max_checks"`
	AllowedToEnd   bool            `json:"allowed_to_end"`
	ConvergeReason string          `json:"converge_reason,omitempty"`
	FollowUpPrompt string          `json:"follow_up_prompt,omitempty"`
}

// CompletionConfig configures a CompletionChecker LoopHook.
type CompletionConfig struct {
	// Store supplies read-only access to persisted Run actions (required).
	Store *store.Store
	// Tasks optionally inspects currently running background tasks for the Run/Session.
	Tasks RunningTaskInspector
	// MaxChecks caps consecutive completion-check follow-up prompts injected within
	// the same Run. Zero defaults to DefaultCompletionMaxChecks; negative values are rejected.
	MaxChecks int
	// RecentSteps bounds the trailing step window (anchored at the latest action step)
	// scanned for unresolved tool errors. Zero defaults to DefaultCompletionRecentSteps;
	// negative values are rejected.
	RecentSteps int
	// MaxTrackedRuns bounds concurrent in-memory per-Run state entries. Zero defaults to
	// DefaultCompletionMaxTrackedRuns; negative values are rejected.
	MaxTrackedRuns int
	// DisableTextGapHeuristic disables pure-rule scanning of explicit unfinished items
	// in the assistant's closing text when callers only want action/task verification.
	DisableTextGapHeuristic bool
}
