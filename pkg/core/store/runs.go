package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
)

const (
	runCols = `id, session_id, parent_run_id, tool_profile, status, current_step, epoch,
		stop_reason, error_message, usage_total_json, metadata_json, started_at, created_at, updated_at, finished_at`
	messageCols = `id, session_id, seq, run_id, step_no, role, content_json, provider, wire_api,
		model, thinking_level, stop_reason, error_message, usage_json, cost_usd, cost_status, metadata_json, created_at`
	actionCols = `id, run_id, session_id, message_id, step_no, action_index, tool_use_id, tool_name,
		resolved_target, args_json, side_effect, state, result_summary, error_message,
		result_content, result_is_error, result_media_json, result_metadata_json,
		blob_path, edit_diff_ref, started_at, finished_at, created_at, updated_at`
)

// CreateRun inserts a new Run in queued or running state with monotonic lease epoch initialized.
func (s *Store) CreateRun(ctx context.Context, r Run) (Run, error) {
	if r.SessionID == "" || r.CurrentStep < 0 || r.Epoch < 0 {
		return Run{}, fmt.Errorf("%w: invalid run fields", ErrInvalidInput)
	}
	if r.Status == "" {
		r.Status = RunStatusQueued
	}
	if r.Status != RunStatusQueued && r.Status != RunStatusRunning {
		return Run{}, fmt.Errorf("%w: initial run status must be queued or running, got %q", ErrInvalidInput, r.Status)
	}
	if r.ToolProfile == "" {
		r.ToolProfile = "full"
	}
	if r.Status == RunStatusRunning && r.Epoch == 0 {
		r.Epoch = 1
	}
	id, err := resolveID(r.ID, IDPrefixRun)
	if err != nil {
		return Run{}, err
	}
	usageRaw, err := marshalJSONField("usage_total", r.UsageTotal)
	if err != nil {
		return Run{}, err
	}
	meta, err := normalizeJSON(r.Metadata, "{}", true)
	if err != nil {
		return Run{}, err
	}
	now := nowUTC()
	nowStr := formatTime(now)
	var startedAt *time.Time
	if r.Status == RunStatusRunning {
		t := now
		startedAt = &t
	}
	out := Run{
		ID: id, SessionID: r.SessionID, ParentRunID: r.ParentRunID, ToolProfile: r.ToolProfile,
		Status: r.Status, CurrentStep: r.CurrentStep, Epoch: r.Epoch,
		UsageTotal: r.UsageTotal.Clone(), Metadata: json.RawMessage(meta),
		StartedAt: startedAt, CreatedAt: now, UpdatedAt: now,
	}
	if out.UsageTotal == (model.UsageSummary{}) {
		out.UsageTotal = model.NewUsageSummary()
	}
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		return execSQL(ctxOrBG(ctx), tx,
			`INSERT INTO runs (`+runCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, ?, NULL)`,
			id, r.SessionID, nullString(r.ParentRunID), r.ToolProfile, string(r.Status),
			r.CurrentStep, r.Epoch, usageRaw, meta, nullTime(startedAt), nowStr, nowStr,
		)
	})
	return out, err
}

// GetRun loads a Run by ID, returning ErrNotFound when absent.
func (s *Store) GetRun(ctx context.Context, id string) (Run, error) {
	return readOne(ctx, s, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, id)
}

// ListRuns returns all runs for a session ordered by creation sequence.
func (s *Store) ListRuns(ctx context.Context, sessionID string) ([]Run, error) {
	return readList(ctx, s, `SELECT `+runCols+` FROM runs WHERE session_id = ? ORDER BY created_at ASC, id ASC`, scanRun, sessionID)
}

// ListRunsPage returns a keyset-paginated slice of runs for sessionID ordered by created_at DESC, id DESC.
// Returns ErrNotFound if sessionID does not exist, and ErrInvalidMarker (wrapping ErrInvalidInput)
// if a non-empty page.Marker does not match an existing run in that session.
func (s *Store) ListRunsPage(ctx context.Context, sessionID string, page PageParams) (PageResult[Run], error) {
	if sessionID == "" {
		return PageResult[Run]{}, fmt.Errorf("%w: session id is required", ErrInvalidInput)
	}
	limit, err := resolvePageLimit(page.Limit)
	if err != nil {
		return PageResult[Run]{}, err
	}
	c := ctxOrBG(ctx)
	var rows []Run
	err = s.WithReadTx(c, func(tx *sql.Tx) error {
		var sessExists int
		if err := tx.QueryRowContext(c, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&sessExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		query := `SELECT ` + runCols + ` FROM runs WHERE session_id = ?`
		args := []any{sessionID}
		if page.Marker != "" {
			var anchorCreatedAt string
			if err := tx.QueryRowContext(c, `SELECT created_at FROM runs WHERE id = ? AND session_id = ?`, page.Marker, sessionID).Scan(&anchorCreatedAt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrInvalidMarker
				}
				return err
			}
			query += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
			args = append(args, anchorCreatedAt, anchorCreatedAt, page.Marker)
		}
		query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
		args = append(args, limit+1)
		var qErr error
		rows, qErr = listRows(c, tx, query, scanRun, args...)
		return qErr
	})
	if err != nil {
		return PageResult[Run]{}, err
	}
	return buildPageResult(rows, limit, func(r Run) string { return r.ID }), nil
}

// ListActiveRuns returns all non-terminal (queued or running) runs across all sessions,
// ordered by creation sequence.
func (s *Store) ListActiveRuns(ctx context.Context) ([]Run, error) {
	return readList(ctx, s, `SELECT `+runCols+` FROM runs WHERE status IN ('queued', 'running') ORDER BY created_at ASC, id ASC`, scanRun)
}

// ListActiveRunsBySession returns all non-terminal (queued or running) runs for sessionID,
// ordered by creation sequence.
func (s *Store) ListActiveRunsBySession(ctx context.Context, sessionID string) ([]Run, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("%w: session id is required", ErrInvalidInput)
	}
	return readList(ctx, s, `SELECT `+runCols+` FROM runs WHERE session_id = ? AND status IN ('queued', 'running') ORDER BY created_at ASC, id ASC`, scanRun, sessionID)
}

// ListClaimedEventsByRun returns inbox events already claimed by runID within sessionID
// in claim order (claimed_at ASC, created_at ASC, rowid ASC).
func (s *Store) ListClaimedEventsByRun(ctx context.Context, sessionID, runID string) ([]InboxEvent, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("%w: session_id and run_id are required", ErrInvalidInput)
	}
	return readList(ctx, s,
		`SELECT `+inboxCols+` FROM event_inbox
		 WHERE session_id = ? AND run_id = ? AND status = 'claimed'
		 ORDER BY claimed_at ASC, created_at ASC, rowid ASC`,
		scanInboxEvent, sessionID, runID,
	)
}

// AcquireRunLease transitions a non-terminal Run to running and increments its monotonic lease epoch.
func (s *Store) AcquireRunLease(ctx context.Context, runID string, expectedEpoch int64) (Run, error) {
	if runID == "" || expectedEpoch < 0 {
		return Run{}, fmt.Errorf("%w: invalid run_id or epoch", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Run, error) {
		cur, err := requireRunEpochTx(c, tx, runID, expectedEpoch)
		if err != nil {
			return Run{}, err
		}
		if cur.Status.IsTerminal() {
			return Run{}, fmt.Errorf("%w: cannot acquire lease on terminal run (%s)", ErrInvalidTransition, cur.Status)
		}
		metaRaw, err := withoutRunTaskWaitMetadata(cur.Metadata)
		if err != nil {
			return Run{}, err
		}
		nowStr := formatTime(nowUTC())
		if err := execSQL(c, tx,
			`UPDATE runs SET status = ?, epoch = epoch + 1, metadata_json = ?, started_at = COALESCE(started_at, ?), updated_at = ? WHERE id = ? AND epoch = ?`,
			string(RunStatusRunning), metaRaw, nowStr, nowStr, runID, expectedEpoch,
		); err != nil {
			return Run{}, err
		}
		return queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, runID)
	})
}

// UpdateRunProgress updates current_step and aggregated usage on an active running Run under epoch fencing.
func (s *Store) UpdateRunProgress(ctx context.Context, runID string, expectedEpoch int64, stepNo int, usage model.UsageSummary) (Run, error) {
	if runID == "" || expectedEpoch < 0 || stepNo < 0 {
		return Run{}, fmt.Errorf("%w: invalid run progress input", ErrInvalidInput)
	}
	usageRaw, err := marshalJSONField("usage_total", usage)
	if err != nil {
		return Run{}, err
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Run, error) {
		cur, err := requireRunEpochTx(c, tx, runID, expectedEpoch)
		if err != nil {
			return Run{}, err
		}
		if cur.Status != RunStatusRunning {
			return Run{}, fmt.Errorf("%w: run %s status %q is not running", ErrInvalidTransition, cur.ID, cur.Status)
		}
		if stepNo < cur.CurrentStep {
			return Run{}, fmt.Errorf("%w: step %d < current %d", ErrInvalidInput, stepNo, cur.CurrentStep)
		}
		if err := execSQL(c, tx,
			`UPDATE runs SET current_step = ?, usage_total_json = ?, updated_at = ? WHERE id = ? AND epoch = ?`,
			stepNo, usageRaw, formatTime(nowUTC()), runID, expectedEpoch,
		); err != nil {
			return Run{}, err
		}
		return queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, runID)
	})
}

// TransitionRunStatus validates and applies a 5-state RunStatus transition fenced by ExpectedEpoch.
func (s *Store) TransitionRunStatus(ctx context.Context, p TransitionRunParams) (Run, error) {
	res, err := s.TransitionRunStatusWithResult(ctx, p)
	if err != nil {
		return Run{}, err
	}
	return res.Run, nil
}

// TransitionRunStatusWithResult applies a 5-state RunStatus transition fenced by ExpectedEpoch
// and returns the updated Run along with any pending steer event IDs discarded in the same transaction.
func (s *Store) TransitionRunStatusWithResult(ctx context.Context, p TransitionRunParams) (TransitionRunResult, error) {
	if p.RunID == "" || p.ExpectedEpoch < 0 || !p.ToStatus.IsValid() ||
		(p.StopReason != "" && !p.StopReason.IsValid()) || (p.CurrentStep != nil && *p.CurrentStep < 0) {
		return TransitionRunResult{}, fmt.Errorf("%w: invalid run transition arguments", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (TransitionRunResult, error) {
		cur, err := requireRunEpochTx(c, tx, p.RunID, p.ExpectedEpoch)
		if err != nil {
			return TransitionRunResult{}, err
		}
		if !canTransitionRun(cur.Status, p.ToStatus) {
			return TransitionRunResult{}, fmt.Errorf("%w: run %s -> %s", ErrInvalidTransition, cur.Status, p.ToStatus)
		}
		nextStep := cur.CurrentStep
		if p.CurrentStep != nil {
			if *p.CurrentStep < cur.CurrentStep {
				return TransitionRunResult{}, fmt.Errorf("%w: step %d < current %d", ErrInvalidInput, *p.CurrentStep, cur.CurrentStep)
			}
			nextStep = *p.CurrentStep
		}
		usage := cur.UsageTotal
		if p.UsageTotal != nil {
			usage = *p.UsageTotal
		}
		usageRaw, err := marshalJSONField("usage_total", usage)
		if err != nil {
			return TransitionRunResult{}, err
		}
		nowStr := formatTime(nowUTC())
		startedAt := nullTime(cur.StartedAt)
		if p.ToStatus == RunStatusRunning && !startedAt.Valid {
			startedAt = sql.NullString{String: nowStr, Valid: true}
		}
		var finished sql.NullString
		metaRaw := string(cur.Metadata)
		if p.ToStatus.IsTerminal() {
			finished = sql.NullString{String: nowStr, Valid: true}
			var metaErr error
			metaRaw, metaErr = withoutRunTaskWaitMetadata(cur.Metadata)
			if metaErr != nil {
				return TransitionRunResult{}, metaErr
			}
		}
		if err := execSQL(c, tx,
			`UPDATE runs SET status = ?, stop_reason = ?, error_message = ?, current_step = ?,
			 usage_total_json = ?, metadata_json = ?, started_at = ?, updated_at = ?, finished_at = ? WHERE id = ? AND epoch = ?`,
			string(p.ToStatus), string(p.StopReason), p.ErrorMessage, nextStep,
			usageRaw, metaRaw, startedAt, nowStr, finished, p.RunID, p.ExpectedEpoch,
		); err != nil {
			return TransitionRunResult{}, err
		}
		var discardedIDs []string
		if p.ToStatus == RunStatusAborted || p.ToStatus == RunStatusFailed {
			if discardedIDs, err = discardPendingSteersTx(c, tx, cur.SessionID, cur.ID, nowStr); err != nil {
				return TransitionRunResult{}, err
			}
		}
		var discardedTaskIDs []string
		if p.ToStatus.IsTerminal() {
			if discardedTaskIDs, err = discardPendingTaskCompletedTx(c, tx, cur.SessionID, cur.ID, nowStr); err != nil {
				return TransitionRunResult{}, err
			}
		}
		updated, err := queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, p.RunID)
		if err != nil {
			return TransitionRunResult{}, err
		}
		return TransitionRunResult{
			Run:                    updated,
			DiscardedSteerEventIDs: discardedIDs,
			DiscardedTaskEventIDs:  discardedTaskIDs,
		}, nil
	})
}

// CommitRunStep atomically appends run-scoped messages, updates step progress/usage, marks
// consumed inbox events, optionally transitions the Run to a terminal state, and discards
// unconsumed pending steer events when aborting/failing—all fenced by ExpectedEpoch.
func (s *Store) CommitRunStep(ctx context.Context, p CommitRunStepParams) (CommitRunStepResult, error) {
	if p.RunID == "" || p.ExpectedEpoch <= 0 ||
		(p.StepNo != nil && *p.StepNo < 0) ||
		(p.ToStatus != "" && !p.ToStatus.IsValid()) ||
		(p.StopReason != "" && !p.StopReason.IsValid()) {
		return CommitRunStepResult{}, fmt.Errorf("%w: invalid commit run step parameters", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (CommitRunStepResult, error) {
		cur, err := requireRunEpochTx(c, tx, p.RunID, p.ExpectedEpoch)
		if err != nil {
			return CommitRunStepResult{}, err
		}
		if cur.Status != RunStatusRunning {
			return CommitRunStepResult{}, fmt.Errorf("%w: run %s status %q is not running", ErrInvalidTransition, cur.ID, cur.Status)
		}
		nextStatus := cur.Status
		if p.ToStatus != "" {
			if !canTransitionRun(cur.Status, p.ToStatus) {
				return CommitRunStepResult{}, fmt.Errorf("%w: run %s -> %s", ErrInvalidTransition, cur.Status, p.ToStatus)
			}
			nextStatus = p.ToStatus
		}
		nextStep := cur.CurrentStep
		if p.StepNo != nil {
			if *p.StepNo < cur.CurrentStep {
				return CommitRunStepResult{}, fmt.Errorf("%w: step %d < current %d", ErrInvalidInput, *p.StepNo, cur.CurrentStep)
			}
			nextStep = *p.StepNo
		}
		usage := cur.UsageTotal
		if p.UsageTotal != nil {
			usage = *p.UsageTotal
		}
		usageRaw, err := marshalJSONField("usage_total", usage)
		if err != nil {
			return CommitRunStepResult{}, err
		}

		nowStr := formatTime(nowUTC())
		for _, evID := range p.ConsumeEventIDs {
			if evID == "" {
				return CommitRunStepResult{}, fmt.Errorf("%w: empty inbox event id in ConsumeEventIDs", ErrInvalidInput)
			}
			res, err := tx.ExecContext(c,
				`UPDATE event_inbox SET status = 'claimed', run_id = ?, claimed_at = ?
				 WHERE id = ? AND session_id = ? AND status = 'pending' AND claimed_at IS NULL`,
				cur.ID, nowStr, evID, cur.SessionID,
			)
			if err != nil {
				return CommitRunStepResult{}, mapSQLiteErr(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return CommitRunStepResult{}, err
			}
			if n == 0 {
				return CommitRunStepResult{}, fmt.Errorf("%w: inbox event %s is not pending for session %s", ErrConflict, evID, cur.SessionID)
			}
		}

		appended := make([]StoredMessage, 0, len(p.Messages))
		for _, m := range p.Messages {
			if m.SessionID != "" && m.SessionID != cur.SessionID {
				return CommitRunStepResult{}, fmt.Errorf("%w: message session %s does not match run session %s", ErrInvalidInput, m.SessionID, cur.SessionID)
			}
			if m.RunID != "" && m.RunID != cur.ID {
				return CommitRunStepResult{}, fmt.Errorf("%w: message run %s does not match run %s", ErrInvalidInput, m.RunID, cur.ID)
			}
			m.SessionID, m.RunID = cur.SessionID, cur.ID
			if m.StepNo == 0 && p.StepNo != nil {
				m.StepNo = *p.StepNo
			}
			stored, err := appendMessageTx(c, tx, m)
			if err != nil {
				return CommitRunStepResult{}, err
			}
			appended = append(appended, stored)
		}

		stopReason := cur.StopReason
		if p.StopReason != "" {
			stopReason = p.StopReason
		}
		errMsg := cur.ErrorMessage
		if p.ErrorMessage != "" {
			errMsg = p.ErrorMessage
		}
		finished := nullTime(cur.FinishedAt)
		if nextStatus.IsTerminal() && !finished.Valid {
			finished = sql.NullString{String: nowStr, Valid: true}
		}
		metaRaw, metaErr := withoutRunTaskWaitMetadata(cur.Metadata)
		if metaErr != nil {
			return CommitRunStepResult{}, metaErr
		}
		if err := execSQL(c, tx,
			`UPDATE runs SET status = ?, stop_reason = ?, error_message = ?, current_step = ?,
			 usage_total_json = ?, metadata_json = ?, updated_at = ?, finished_at = ? WHERE id = ? AND epoch = ?`,
			string(nextStatus), string(stopReason), errMsg, nextStep,
			usageRaw, metaRaw, nowStr, finished, cur.ID, p.ExpectedEpoch,
		); err != nil {
			return CommitRunStepResult{}, err
		}

		var discardedIDs []string
		if p.DiscardPendingSteer || nextStatus == RunStatusAborted || nextStatus == RunStatusFailed {
			if discardedIDs, err = discardPendingSteersTx(c, tx, cur.SessionID, cur.ID, nowStr); err != nil {
				return CommitRunStepResult{}, err
			}
		}
		var discardedTaskIDs []string
		if nextStatus.IsTerminal() {
			if discardedTaskIDs, err = discardPendingTaskCompletedTx(c, tx, cur.SessionID, cur.ID, nowStr); err != nil {
				return CommitRunStepResult{}, err
			}
		}
		updatedRun, err := queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, cur.ID)
		if err != nil {
			return CommitRunStepResult{}, err
		}
		return CommitRunStepResult{
			Run:                    updatedRun,
			Messages:               appended,
			DiscardedSteerCount:    int64(len(discardedIDs)),
			DiscardedSteerEventIDs: discardedIDs,
			DiscardedTaskEventIDs:  discardedTaskIDs,
		}, nil
	})
}

// RunTaskWait records durable suspension metadata for a Run waiting on a background task.
// Persisted inside runs.metadata_json under the "task_wait" key so the 5-state RunStatus
// machine (queued | running | completed | aborted | failed) remains strictly unchanged.
type RunTaskWait struct {
	TaskID    string    `json:"task_id"`
	StepNo    int       `json:"step_no"`
	ActionID  string    `json:"action_id"`
	ToolUseID string    `json:"tool_use_id"`
	ToolName  string    `json:"tool_name"`
	WaitingAt time.Time `json:"waiting_at"`
}

const runMetadataKeyTaskWait = "task_wait"

// ParseRunTaskWait extracts any active background-task wait record from run.Metadata.
func ParseRunTaskWait(run Run) (*RunTaskWait, bool) {
	if len(run.Metadata) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(run.Metadata, &obj); err != nil {
		return nil, false
	}
	raw, ok := obj[runMetadataKeyTaskWait]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var wait RunTaskWait
	if err := json.Unmarshal(raw, &wait); err != nil {
		return nil, false
	}
	if strings.TrimSpace(wait.TaskID) == "" {
		return nil, false
	}
	return &wait, true
}

// SuspendRunTaskWaitParams configures atomic Run suspension for a background task wait.
type SuspendRunTaskWaitParams struct {
	RunID         string
	ExpectedEpoch int64
	Wait          RunTaskWait
}

// SuspendRunTaskWaitResult reports whether the target task had already completed in
// event_inbox (AlreadyCompleted == true, no suspension persisted) or the Run durably
// entered waiting state (AlreadyCompleted == false).
type SuspendRunTaskWaitResult struct {
	Run              Run
	AlreadyCompleted bool
	CompletionEvent  *InboxEvent
}

// SuspendRunForTaskWait atomically checks event_inbox for an already-persisted
// task_completed event matching (Wait.TaskID, RunID) before persisting task_wait
// metadata onto runs.metadata_json under ExpectedEpoch fencing.
//
// Checking and persisting in one SQLite write transaction eliminates the lost-wakeup
// race when a background task finishes right before the Run suspends.
func (s *Store) SuspendRunForTaskWait(ctx context.Context, p SuspendRunTaskWaitParams) (SuspendRunTaskWaitResult, error) {
	p.RunID = strings.TrimSpace(p.RunID)
	p.Wait.TaskID = strings.TrimSpace(p.Wait.TaskID)
	p.Wait.ActionID = strings.TrimSpace(p.Wait.ActionID)
	p.Wait.ToolUseID = strings.TrimSpace(p.Wait.ToolUseID)
	p.Wait.ToolName = strings.TrimSpace(p.Wait.ToolName)
	if p.RunID == "" || p.ExpectedEpoch <= 0 || p.Wait.TaskID == "" || p.Wait.StepNo < 0 || p.Wait.ActionID == "" || p.Wait.ToolUseID == "" {
		return SuspendRunTaskWaitResult{}, fmt.Errorf("%w: invalid suspend task wait parameters", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (SuspendRunTaskWaitResult, error) {
		cur, err := requireRunEpochTx(c, tx, p.RunID, p.ExpectedEpoch)
		if err != nil {
			return SuspendRunTaskWaitResult{}, err
		}
		if cur.Status != RunStatusRunning {
			return SuspendRunTaskWaitResult{}, fmt.Errorf("%w: run %s status %q is not running", ErrInvalidTransition, cur.ID, cur.Status)
		}

		idemKey := TaskCompletedIdempotencyKey(p.Wait.TaskID, cur.ID)
		existing, evErr := queryOne(c, tx,
			`SELECT `+inboxCols+` FROM event_inbox
			 WHERE idempotency_key = ? AND session_id = ? AND type = 'task_completed'`,
			scanInboxEvent, idemKey, cur.SessionID,
		)
		if evErr != nil && !errors.Is(evErr, ErrNotFound) {
			return SuspendRunTaskWaitResult{}, evErr
		}
		if evErr == nil && (existing.Status == InboxEventStatusPending || existing.Status == InboxEventStatusClaimed) {
			return SuspendRunTaskWaitResult{
				Run:              cur,
				AlreadyCompleted: true,
				CompletionEvent:  &existing,
			}, nil
		}

		now := nowUTC()
		wait := p.Wait
		if wait.WaitingAt.IsZero() {
			wait.WaitingAt = now
		} else {
			wait.WaitingAt = wait.WaitingAt.UTC()
		}
		metaRaw, err := withRunTaskWaitMetadata(cur.Metadata, wait)
		if err != nil {
			return SuspendRunTaskWaitResult{}, err
		}
		if err := execSQL(c, tx,
			`UPDATE runs SET metadata_json = ?, updated_at = ? WHERE id = ? AND epoch = ?`,
			metaRaw, formatTime(now), cur.ID, p.ExpectedEpoch,
		); err != nil {
			return SuspendRunTaskWaitResult{}, err
		}
		updated, err := queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, cur.ID)
		if err != nil {
			return SuspendRunTaskWaitResult{}, err
		}
		return SuspendRunTaskWaitResult{
			Run:              updated,
			AlreadyCompleted: false,
		}, nil
	})
}

// ClaimWaitingRunWakeupParams configures atomic lease re-acquisition and wait-state
// clearing for a suspended Run being woken up.
type ClaimWaitingRunWakeupParams struct {
	RunID         string
	ExpectedEpoch int64
}

// ClaimWaitingRunWakeupResult returns the re-leased Run (with incremented Epoch and
// cleared task_wait metadata), its prior wait record, and any matching pending
// task_completed inbox event.
type ClaimWaitingRunWakeupResult struct {
	Run             Run
	Wait            RunTaskWait
	CompletionEvent *InboxEvent
}

// ClaimWaitingRunWakeup atomically verifies the Run is waiting under ExpectedEpoch,
// increments its monotonic lease epoch, clears task_wait from runs.metadata_json,
// and fetches any matching pending task_completed event for (Wait.TaskID, RunID).
func (s *Store) ClaimWaitingRunWakeup(ctx context.Context, p ClaimWaitingRunWakeupParams) (ClaimWaitingRunWakeupResult, error) {
	p.RunID = strings.TrimSpace(p.RunID)
	if p.RunID == "" || p.ExpectedEpoch <= 0 {
		return ClaimWaitingRunWakeupResult{}, fmt.Errorf("%w: invalid claim waiting run wakeup parameters", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (ClaimWaitingRunWakeupResult, error) {
		cur, err := requireRunEpochTx(c, tx, p.RunID, p.ExpectedEpoch)
		if err != nil {
			return ClaimWaitingRunWakeupResult{}, err
		}
		if cur.Status != RunStatusRunning {
			return ClaimWaitingRunWakeupResult{}, fmt.Errorf("%w: run %s status %q is not running", ErrInvalidTransition, cur.ID, cur.Status)
		}
		wait, ok := ParseRunTaskWait(cur)
		if !ok {
			return ClaimWaitingRunWakeupResult{}, fmt.Errorf("%w: run %s is not waiting for a background task", ErrInvalidTransition, cur.ID)
		}

		idemKey := TaskCompletedIdempotencyKey(wait.TaskID, cur.ID)
		var compEv *InboxEvent
		ev, evErr := queryOne(c, tx,
			`SELECT `+inboxCols+` FROM event_inbox
			 WHERE idempotency_key = ? AND session_id = ? AND type = 'task_completed' AND status = 'pending' AND claimed_at IS NULL`,
			scanInboxEvent, idemKey, cur.SessionID,
		)
		if evErr != nil && !errors.Is(evErr, ErrNotFound) {
			return ClaimWaitingRunWakeupResult{}, evErr
		}
		if evErr == nil {
			compEv = &ev
		}

		metaRaw, err := withoutRunTaskWaitMetadata(cur.Metadata)
		if err != nil {
			return ClaimWaitingRunWakeupResult{}, err
		}
		nowStr := formatTime(nowUTC())
		if err := execSQL(c, tx,
			`UPDATE runs SET epoch = epoch + 1, metadata_json = ?, updated_at = ? WHERE id = ? AND epoch = ?`,
			metaRaw, nowStr, cur.ID, p.ExpectedEpoch,
		); err != nil {
			return ClaimWaitingRunWakeupResult{}, err
		}
		updated, err := queryOne(c, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, cur.ID)
		if err != nil {
			return ClaimWaitingRunWakeupResult{}, err
		}
		return ClaimWaitingRunWakeupResult{
			Run:             updated,
			Wait:            *wait,
			CompletionEvent: compEv,
		}, nil
	})
}

func withRunTaskWaitMetadata(raw json.RawMessage, wait RunTaskWait) (string, error) {
	obj := make(map[string]json.RawMessage)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &obj); err != nil {
			return "", fmt.Errorf("decode run metadata: %w", err)
		}
	}
	waitBytes, err := json.Marshal(wait)
	if err != nil {
		return "", fmt.Errorf("encode task_wait metadata: %w", err)
	}
	obj[runMetadataKeyTaskWait] = json.RawMessage(waitBytes)
	out, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("encode run metadata: %w", err)
	}
	return string(out), nil
}

func withoutRunTaskWaitMetadata(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "{}", nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", fmt.Errorf("decode run metadata: %w", err)
	}
	if _, exists := obj[runMetadataKeyTaskWait]; !exists {
		return normalizeJSON(raw, "{}", true)
	}
	delete(obj, runMetadataKeyTaskWait)
	if len(obj) == 0 {
		return "{}", nil
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("encode run metadata: %w", err)
	}
	return string(out), nil
}

// AppendMessage appends an immutable session-level message (RunID must be empty).
// Messages belonging to an active Run must use CommitRunStep or CommitAssistantStepActions
// so they remain strictly fenced by ExpectedEpoch.
func (s *Store) AppendMessage(ctx context.Context, m StoredMessage) (StoredMessage, error) {
	if m.RunID != "" {
		return StoredMessage{}, fmt.Errorf("%w: run-scoped messages must use CommitRunStep or CommitAssistantStepActions", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (StoredMessage, error) {
		return appendMessageTx(c, tx, m)
	})
}

// GetMessage loads a persisted message by ID, returning ErrNotFound when absent.
func (s *Store) GetMessage(ctx context.Context, id string) (StoredMessage, error) {
	return readOne(ctx, s, `SELECT `+messageCols+` FROM messages WHERE id = ?`, scanMessage, id)
}

// ListMessages returns all messages in a session ordered by linear seq ASC.
func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]StoredMessage, error) {
	return readList(ctx, s, `SELECT `+messageCols+` FROM messages WHERE session_id = ? ORDER BY seq ASC`, scanMessage, sessionID)
}

// ListMessagesPage returns a keyset-paginated slice of messages in a session ordered by seq ASC.
// Returns ErrNotFound if sessionID does not exist, and ErrInvalidMarker (wrapping ErrInvalidInput)
// if a non-empty page.Marker is malformed or does not match an existing message seq in that session.
func (s *Store) ListMessagesPage(ctx context.Context, sessionID string, page PageParams) (PageResult[StoredMessage], error) {
	if sessionID == "" {
		return PageResult[StoredMessage]{}, fmt.Errorf("%w: session id is required", ErrInvalidInput)
	}
	limit, err := resolvePageLimit(page.Limit)
	if err != nil {
		return PageResult[StoredMessage]{}, err
	}
	c := ctxOrBG(ctx)
	var rows []StoredMessage
	err = s.WithReadTx(c, func(tx *sql.Tx) error {
		var sessExists int
		if err := tx.QueryRowContext(c, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&sessExists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		query := `SELECT ` + messageCols + ` FROM messages WHERE session_id = ?`
		args := []any{sessionID}
		if page.Marker != "" {
			anchorSeq, ok := parseMessageMarker(page.Marker)
			if !ok {
				return ErrInvalidMarker
			}
			var msgExists int
			if err := tx.QueryRowContext(c, `SELECT 1 FROM messages WHERE session_id = ? AND seq = ?`, sessionID, anchorSeq).Scan(&msgExists); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrInvalidMarker
				}
				return err
			}
			query += ` AND seq > ?`
			args = append(args, anchorSeq)
		}
		query += ` ORDER BY seq ASC LIMIT ?`
		args = append(args, limit+1)
		var qErr error
		rows, qErr = listRows(c, tx, query, scanMessage, args...)
		return qErr
	})
	if err != nil {
		return PageResult[StoredMessage]{}, err
	}
	return buildPageResult(rows, limit, func(m StoredMessage) string { return strconv.FormatInt(m.Seq, 10) }), nil
}

func parseMessageMarker(marker string) (int64, bool) {
	seq, err := strconv.ParseInt(marker, 10, 64)
	if err != nil || seq <= 0 || strconv.FormatInt(seq, 10) != marker {
		return 0, false
	}
	return seq, true
}

// ResolveForkSeq resolves (runID, stepNo) to the inclusive message sequence boundary up_to_seq.
func (s *Store) ResolveForkSeq(ctx context.Context, sessionID, runID string, stepNo int) (int64, error) {
	if s == nil || s.closed.Load() {
		return 0, ErrClosed
	}
	return resolveForkSeqTx(ctxOrBG(ctx), s.db, sessionID, runID, stepNo)
}

func resolveForkSeqTx(ctx context.Context, db dbRunner, sessionID, runID string, stepNo int) (int64, error) {
	if sessionID == "" || runID == "" || stepNo < 0 {
		return 0, fmt.Errorf("%w: invalid fork lookup parameters", ErrInvalidInput)
	}
	var runSessID string
	if err := db.QueryRowContext(ctx, `SELECT session_id FROM runs WHERE id = ?`, runID).Scan(&runSessID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if runSessID != sessionID {
		return 0, fmt.Errorf("%w: run %s does not belong to session %s", ErrNotFound, runID, sessionID)
	}
	var maxSeq sql.NullInt64
	if err := db.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM messages WHERE session_id = ? AND run_id = ? AND step_no <= ?`,
		sessionID, runID, stepNo,
	).Scan(&maxSeq); err != nil {
		return 0, err
	}
	if !maxSeq.Valid {
		return 0, fmt.Errorf("%w: no messages for run %s up to step %d", ErrNotFound, runID, stepNo)
	}
	if err := validateForkBoundaryTx(ctx, db, sessionID, maxSeq.Int64); err != nil {
		return 0, err
	}
	return maxSeq.Int64, nil
}

// ValidateForkBoundary checks that slicing sessionID at upToSeq yields a self-consistent history
// with no unfinished step actions and no unpaired tool_use blocks.
func (s *Store) ValidateForkBoundary(ctx context.Context, sessionID string, upToSeq int64) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if sessionID == "" || upToSeq < 0 {
		return fmt.Errorf("%w: invalid fork boundary parameters", ErrInvalidInput)
	}
	return validateForkBoundaryTx(ctxOrBG(ctx), s.db, sessionID, upToSeq)
}

type safeToolUseKey struct {
	runID     string
	stepNo    int
	toolUseID string
}

func orderedMessagesBySeq(msgs []StoredMessage) []StoredMessage {
	if len(msgs) <= 1 {
		return msgs
	}
	sorted := true
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Seq < msgs[i-1].Seq {
			sorted = false
			break
		}
	}
	if sorted {
		return msgs
	}
	cp := slices.Clone(msgs)
	slices.SortStableFunc(cp, func(a, b StoredMessage) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	return cp
}

func applyMessageToolPairs(unmatched map[safeToolUseKey]int, m StoredMessage) {
	// Align with model.TransformMessages: aborted or errored assistant messages from an
	// interrupted stream never produce paired actions or tool_result rows, so any partial
	// tool_use blocks they contain must not block subsequent safe boundaries or forks.
	if m.Role == model.RoleAssistant && (m.StopReason == model.StopReasonAborted || m.StopReason == model.StopReasonError) {
		return
	}
	for _, blk := range m.Content {
		switch blk.Type {
		case model.BlockTypeToolUse:
			if m.Role == model.RoleAssistant && blk.ToolUseID != "" {
				key := safeToolUseKey{runID: m.RunID, stepNo: m.StepNo, toolUseID: blk.ToolUseID}
				unmatched[key]++
			}
		case model.BlockTypeToolResult:
			if blk.ToolUseID != "" {
				key := safeToolUseKey{runID: m.RunID, stepNo: m.StepNo, toolUseID: blk.ToolUseID}
				if count := unmatched[key]; count > 1 {
					unmatched[key] = count - 1
				} else {
					delete(unmatched, key)
				}
			}
		}
	}
}

// ValidateSafeMessageBoundary checks that slicing msgs at inclusive sequence upToSeq never splits
// an assistant tool_use block from its matching tool_result block. Shared by ForkSession and
// level-2 context compaction so both enforce the exact same message boundary invariant.
func ValidateSafeMessageBoundary(msgs []StoredMessage, upToSeq int64) error {
	if upToSeq <= 0 {
		return nil
	}
	ordered := orderedMessagesBySeq(msgs)
	unmatched := make(map[safeToolUseKey]int)
	for _, m := range ordered {
		if m.Seq > upToSeq {
			break
		}
		applyMessageToolPairs(unmatched, m)
	}
	if len(unmatched) > 0 {
		remaining := 0
		for _, count := range unmatched {
			remaining += count
		}
		return fmt.Errorf("%w: %d unpaired tool_use block(s) exist at seq %d", ErrIncompleteStep, remaining, upToSeq)
	}
	return nil
}

// FindSafeBoundarySeq finds the largest message Seq <= maxSeq in msgs that forms a safe boundary
// (zero unpaired tool_use blocks, never splitting a tool_use/tool_result pair).
// Returns (0, false) if no message with 0 < Seq <= maxSeq forms a safe boundary.
func FindSafeBoundarySeq(msgs []StoredMessage, maxSeq int64) (int64, bool) {
	if maxSeq <= 0 || len(msgs) == 0 {
		return 0, false
	}
	ordered := orderedMessagesBySeq(msgs)
	unmatched := make(map[safeToolUseKey]int)
	var (
		bestSeq int64
		found   bool
	)
	for i := 0; i < len(ordered); i++ {
		m := ordered[i]
		if m.Seq <= 0 {
			continue
		}
		if m.Seq > maxSeq {
			break
		}
		applyMessageToolPairs(unmatched, m)
		// If multiple synthetic rows share the same Seq, evaluate safety at the end of the group.
		if i+1 < len(ordered) && ordered[i+1].Seq == m.Seq {
			continue
		}
		if len(unmatched) == 0 {
			bestSeq = m.Seq
			found = true
		}
	}
	return bestSeq, found
}

// validateForkBoundaryTx ensures slicing sessionID at upToSeq yields a self-consistent history
// with no unfinished step actions and no unpaired tool_use blocks.
func validateForkBoundaryTx(ctx context.Context, db dbRunner, sessionID string, upToSeq int64) error {
	if upToSeq <= 0 {
		return nil
	}
	var incompleteActions int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM actions a
		 JOIN messages m ON m.id = a.message_id
		 WHERE a.session_id = ? AND m.seq <= ? AND a.state NOT IN ('ACCEPTED', 'BLOCKED')`,
		sessionID, upToSeq,
	).Scan(&incompleteActions); err != nil {
		return err
	}
	if incompleteActions > 0 {
		return fmt.Errorf("%w: %d unfinished action(s) exist at or before seq %d", ErrIncompleteStep, incompleteActions, upToSeq)
	}

	msgs, err := listRows(ctx, db,
		`SELECT `+messageCols+` FROM messages WHERE session_id = ? AND seq <= ? ORDER BY seq ASC`,
		scanMessage, sessionID, upToSeq,
	)
	if err != nil {
		return err
	}
	return ValidateSafeMessageBoundary(msgs, upToSeq)
}

// CommitAssistantStepActions atomically persists an assistant message and its step actions
// as StatePending inside a single write transaction fenced by ExpectedEpoch.
func (s *Store) CommitAssistantStepActions(ctx context.Context, p CommitStepActionsParams) (StoredMessage, []Action, error) {
	if p.RunID == "" || p.ExpectedEpoch < 0 || p.StepNo < 0 || p.Message.Role != model.RoleAssistant || len(p.Actions) == 0 {
		return StoredMessage{}, nil, fmt.Errorf("%w: invalid commit step actions parameters", ErrInvalidInput)
	}
	type stepOut struct {
		msg     StoredMessage
		actions []Action
	}
	res, err := withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (stepOut, error) {
		run, err := requireRunEpochTx(c, tx, p.RunID, p.ExpectedEpoch)
		if err != nil {
			return stepOut{}, err
		}
		if run.Status != RunStatusRunning {
			return stepOut{}, fmt.Errorf("%w: run %s status %q is not running", ErrInvalidTransition, run.ID, run.Status)
		}
		if p.StepNo < run.CurrentStep {
			return stepOut{}, fmt.Errorf("%w: step %d < current %d", ErrInvalidInput, p.StepNo, run.CurrentStep)
		}
		m := p.Message
		m.SessionID, m.RunID, m.StepNo = run.SessionID, run.ID, p.StepNo
		msg, err := appendMessageTx(c, tx, m)
		if err != nil {
			return stepOut{}, err
		}
		now := nowUTC()
		nowStr := formatTime(now)
		actions := make([]Action, 0, len(p.Actions))
		for idx, item := range p.Actions {
			if item.ToolUseID == "" || item.ToolName == "" {
				return stepOut{}, fmt.Errorf("%w: action[%d] missing tool_use_id or tool_name", ErrInvalidInput, idx)
			}
			actID, err := resolveID(item.ID, IDPrefixAction)
			if err != nil {
				return stepOut{}, err
			}
			argsRaw, err := normalizeJSON(item.ArgsJSON, "{}", true)
			if err != nil {
				return stepOut{}, err
			}
			if err := execSQL(c, tx,
				`INSERT INTO actions (`+actionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', 0, NULL, '{}', '', '', NULL, NULL, ?, ?)`,
				actID, run.ID, run.SessionID, msg.ID, p.StepNo, idx, item.ToolUseID, item.ToolName,
				item.ResolvedTarget, argsRaw, boolToInt(item.SideEffect), string(ActionStatePending), nowStr, nowStr,
			); err != nil {
				return stepOut{}, err
			}
			actions = append(actions, Action{
				ID: actID, RunID: run.ID, SessionID: run.SessionID, MessageID: msg.ID,
				StepNo: p.StepNo, ActionIndex: idx, ToolUseID: item.ToolUseID, ToolName: item.ToolName,
				ResolvedTarget: item.ResolvedTarget, ArgsJSON: json.RawMessage(argsRaw),
				SideEffect: item.SideEffect, State: ActionStatePending, CreatedAt: now, UpdatedAt: now,
			})
		}
		usage := run.UsageTotal
		if p.UsageTotal != nil {
			usage = *p.UsageTotal
		}
		usageRaw, err := marshalJSONField("usage_total", usage)
		if err != nil {
			return stepOut{}, err
		}
		if err := execSQL(c, tx,
			`UPDATE runs SET current_step = ?, usage_total_json = ?, updated_at = ? WHERE id = ? AND epoch = ?`,
			p.StepNo, usageRaw, nowStr, run.ID, p.ExpectedEpoch,
		); err != nil {
			return stepOut{}, err
		}
		return stepOut{msg: msg, actions: actions}, nil
	})
	return res.msg, res.actions, err
}

// GetAction loads an Action by ID, returning ErrNotFound when absent.
func (s *Store) GetAction(ctx context.Context, id string) (Action, error) {
	return readOne(ctx, s, `SELECT `+actionCols+` FROM actions WHERE id = ?`, scanAction, id)
}

// ListActionsByRun returns all actions for a run ordered by step_no and action_index.
func (s *Store) ListActionsByRun(ctx context.Context, runID string) ([]Action, error) {
	return readList(ctx, s, `SELECT `+actionCols+` FROM actions WHERE run_id = ? ORDER BY step_no ASC, action_index ASC`, scanAction, runID)
}

// TransitionActionState applies a validated 5-state ActionState transition while preserving
// immutable snapshot columns and blocking side-effect re-execution.
func (s *Store) TransitionActionState(ctx context.Context, p TransitionActionParams) (Action, error) {
	if p.ActionID == "" || !p.ToState.IsValid() || p.ExpectedEpoch < 0 {
		return Action{}, fmt.Errorf("%w: invalid action transition arguments", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Action, error) {
		cur, err := queryOne(c, tx, `SELECT `+actionCols+` FROM actions WHERE id = ?`, scanAction, p.ActionID)
		if err != nil {
			return Action{}, err
		}
		if !canTransitionAction(cur.State, p.ToState, cur.SideEffect) {
			return Action{}, fmt.Errorf("%w: action %s -> %s (side_effect=%v)", ErrInvalidTransition, cur.State, p.ToState, cur.SideEffect)
		}
		if cur.State == ActionStateUnknown {
			// Post-crash manual resolution of UNKNOWN -> ACCEPTED/BLOCKED operates on a
			// terminated Run where no active execution lease exists; if ExpectedEpoch is
			// explicitly supplied, still verify it matches the Run's current epoch.
			if p.ExpectedEpoch > 0 {
				if _, err := requireRunEpochTx(c, tx, cur.RunID, p.ExpectedEpoch); err != nil {
					return Action{}, err
				}
			}
		} else {
			if p.ExpectedEpoch <= 0 {
				return Action{}, fmt.Errorf("%w: expected_epoch must be positive for %s -> %s", ErrInvalidInput, cur.State, p.ToState)
			}
			run, err := requireRunEpochTx(c, tx, cur.RunID, p.ExpectedEpoch)
			if err != nil {
				return Action{}, err
			}
			if run.Status != RunStatusRunning {
				return Action{}, fmt.Errorf("%w: run %s status %q is not running", ErrInvalidTransition, run.ID, run.Status)
			}
		}
		now := nowUTC()
		startedAt, finishedAt := cur.StartedAt, cur.FinishedAt
		if p.ToState == ActionStateRunning {
			startedAt = &now
		}
		if p.ToState.IsTerminal() || p.ToState == ActionStateUnknown {
			finishedAt = &now
		}
		var mediaNS sql.NullString
		if p.ResultMedia != nil {
			mediaRaw, err := marshalJSONField("result_media", p.ResultMedia)
			if err != nil {
				return Action{}, err
			}
			mediaNS = sql.NullString{String: mediaRaw, Valid: true}
		}
		metaJSON := "{}"
		if len(p.ResultMetadata) > 0 {
			metaJSON, err = marshalJSONField("result_metadata", p.ResultMetadata)
			if err != nil {
				return Action{}, err
			}
		}
		if err := execSQL(c, tx,
			`UPDATE actions SET state = ?, result_summary = ?, error_message = ?,
			 result_content = ?, result_is_error = ?, result_media_json = ?, result_metadata_json = ?,
			 blob_path = ?, edit_diff_ref = ?, started_at = ?, finished_at = ?, updated_at = ? WHERE id = ?`,
			string(p.ToState), p.ResultSummary, p.ErrorMessage,
			p.ResultContent, boolToInt(p.ResultIsError), mediaNS, metaJSON,
			p.BlobPath, p.EditDiffRef, nullTime(startedAt), nullTime(finishedAt), formatTime(now), cur.ID,
		); err != nil {
			return Action{}, err
		}
		return queryOne(c, tx, `SELECT `+actionCols+` FROM actions WHERE id = ?`, scanAction, cur.ID)
	})
}

// UnknownActionDecision represents the user's manual verification decision for an UNKNOWN action.
type UnknownActionDecision string

const (
	// UnknownActionDecisionAccepted confirms an interrupted side-effect action succeeded or is acceptable (UNKNOWN -> ACCEPTED).
	UnknownActionDecisionAccepted UnknownActionDecision = "accepted"
	// UnknownActionDecisionDiscarded rejects and skips an interrupted side-effect action (UNKNOWN -> BLOCKED).
	UnknownActionDecisionDiscarded UnknownActionDecision = "discarded"
)

// IsValid reports whether d is a supported UnknownActionDecision.
func (d UnknownActionDecision) IsValid() bool {
	return d == UnknownActionDecisionAccepted || d == UnknownActionDecisionDiscarded
}

// ResolveUnknownActionParams configures a manual post-crash resolution of an ActionStateUnknown action.
type ResolveUnknownActionParams struct {
	ActionID string                `json:"action_id"`
	Decision UnknownActionDecision `json:"decision"`
	Note     string                `json:"note,omitempty"`
}

const (
	maxResolutionSummaryBytes  = 512
	defaultAcceptedActionNote  = "manually confirmed as accepted"
	defaultDiscardedActionNote = "manually discarded after crash"
)

// ResolveUnknownAction atomically resolves an ActionStateUnknown action based on an explicit
// user verification decision ("accepted" -> ACCEPTED, "discarded" -> BLOCKED), persisting
// resolution metadata and timestamps. Non-UNKNOWN actions fail with ErrInvalidTransition.
func (s *Store) ResolveUnknownAction(ctx context.Context, p ResolveUnknownActionParams) (Action, error) {
	actionID := strings.TrimSpace(p.ActionID)
	decision := UnknownActionDecision(strings.TrimSpace(string(p.Decision)))
	note := strings.TrimSpace(p.Note)
	if actionID == "" || !decision.IsValid() {
		return Action{}, fmt.Errorf("%w: action_id and valid decision (accepted|discarded) are required", ErrInvalidInput)
	}
	return withTxVal(ctx, s, func(c context.Context, tx *sql.Tx) (Action, error) {
		cur, err := queryOne(c, tx, `SELECT `+actionCols+` FROM actions WHERE id = ?`, scanAction, actionID)
		if err != nil {
			return Action{}, err
		}
		if cur.State != ActionStateUnknown {
			return Action{}, fmt.Errorf("%w: action %s state %q is not %q", ErrInvalidTransition, cur.ID, cur.State, ActionStateUnknown)
		}

		now := nowUTC()
		nowStr := formatTime(now)
		meta := make(map[string]string, len(cur.ResultMetadata)+3)
		maps.Copy(meta, cur.ResultMetadata)
		meta["resolution_decision"] = string(decision)
		meta["resolved_at"] = nowStr
		if note != "" {
			meta["resolution_note"] = note
		} else {
			delete(meta, "resolution_note")
		}
		metaJSON, err := marshalJSONField("result_metadata", meta)
		if err != nil {
			return Action{}, err
		}

		var (
			toState       ActionState
			resultSummary string
			errorMessage  string
			resultContent string
			resultIsError bool
		)
		switch decision {
		case UnknownActionDecisionAccepted:
			toState = ActionStateAccepted
			text := note
			if text == "" {
				text = defaultAcceptedActionNote
			}
			resultSummary = summarizeActionText(text)
			if cur.BlobPath == "" {
				resultContent = text
			}
			resultIsError = false
		case UnknownActionDecisionDiscarded:
			toState = ActionStateBlocked
			text := note
			if text == "" {
				text = defaultDiscardedActionNote
			}
			errorMessage = summarizeActionText(text)
			if cur.BlobPath == "" {
				resultContent = text
			}
			resultIsError = true
		}

		var mediaNS sql.NullString
		if cur.ResultMedia != nil {
			mediaRaw, err := marshalJSONField("result_media", cur.ResultMedia)
			if err != nil {
				return Action{}, err
			}
			mediaNS = sql.NullString{String: mediaRaw, Valid: true}
		}

		if err := execSQL(c, tx,
			`UPDATE actions SET state = ?, result_summary = ?, error_message = ?,
			 result_content = ?, result_is_error = ?, result_media_json = ?, result_metadata_json = ?,
			 blob_path = ?, edit_diff_ref = ?, started_at = ?, finished_at = ?, updated_at = ? WHERE id = ?`,
			string(toState), resultSummary, errorMessage,
			resultContent, boolToInt(resultIsError), mediaNS, metaJSON,
			cur.BlobPath, cur.EditDiffRef, nullTime(cur.StartedAt), nowStr, nowStr, cur.ID,
		); err != nil {
			return Action{}, err
		}
		return queryOne(c, tx, `SELECT `+actionCols+` FROM actions WHERE id = ?`, scanAction, cur.ID)
	})
}

func summarizeActionText(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= maxResolutionSummaryBytes {
		return trimmed
	}
	n := maxResolutionSummaryBytes - 3
	for n > 0 && !utf8.RuneStart(trimmed[n]) {
		n--
	}
	return trimmed[:n] + "..."
}

func appendMessageTx(ctx context.Context, tx *sql.Tx, m StoredMessage) (StoredMessage, error) {
	if m.SessionID == "" || !m.Role.IsValid() || m.StepNo < 0 ||
		(m.WireAPI != "" && !m.WireAPI.IsValid()) ||
		(m.ThinkingLevel != "" && !m.ThinkingLevel.IsValid()) ||
		(m.StopReason != "" && !m.StopReason.IsValid()) {
		return StoredMessage{}, fmt.Errorf("%w: invalid message metadata fields", ErrInvalidInput)
	}
	if m.Usage != nil && !m.Usage.IsValid() {
		return StoredMessage{}, fmt.Errorf("%w: invalid usage buckets", ErrInvalidInput)
	}
	cost := m.Cost.Clone()
	if cost.Status == "" && cost.CostUSD == nil {
		cost.Status = model.CostStatusUnknown
	}
	if !cost.IsValid() {
		return StoredMessage{}, fmt.Errorf("%w: invalid cost invariant (status=%q)", ErrInvalidInput, cost.Status)
	}
	id, err := resolveID(m.ID, IDPrefixMessage)
	if err != nil {
		return StoredMessage{}, err
	}
	blocks := m.Content
	if blocks == nil {
		blocks = []model.ContentBlock{}
	}
	contentRaw, err := marshalJSONField("content", blocks)
	if err != nil {
		return StoredMessage{}, err
	}
	var usageNS sql.NullString
	if m.Usage != nil {
		uRaw, err := marshalJSONField("usage", m.Usage)
		if err != nil {
			return StoredMessage{}, err
		}
		usageNS = sql.NullString{String: uRaw, Valid: true}
	}
	var costNF sql.NullFloat64
	if cost.Status != model.CostStatusUnknown && cost.CostUSD != nil {
		costNF = sql.NullFloat64{Float64: *cost.CostUSD, Valid: true}
	}
	meta, err := normalizeJSON(m.Metadata, "{}", true)
	if err != nil {
		return StoredMessage{}, err
	}
	var nextSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM messages WHERE session_id = ?`, m.SessionID).Scan(&nextSeq); err != nil {
		return StoredMessage{}, err
	}
	now := nowUTC()
	if err := execSQL(ctx, tx,
		`INSERT INTO messages (`+messageCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, m.SessionID, nextSeq, nullString(m.RunID), m.StepNo, string(m.Role), contentRaw,
		m.Provider, string(m.WireAPI), m.Model, string(m.ThinkingLevel), string(m.StopReason),
		m.ErrorMessage, usageNS, costNF, string(cost.Status), meta, formatTime(now),
	); err != nil {
		return StoredMessage{}, err
	}
	out := m
	out.ID, out.Seq, out.Content, out.Usage, out.Cost, out.Metadata, out.CreatedAt = id, nextSeq, blocks, m.Usage.Clone(), cost, json.RawMessage(meta), now
	return out, nil
}

func requireRunEpochTx(ctx context.Context, tx *sql.Tx, runID string, expectedEpoch int64) (Run, error) {
	cur, err := queryOne(ctx, tx, `SELECT `+runCols+` FROM runs WHERE id = ?`, scanRun, runID)
	if err != nil {
		return Run{}, err
	}
	if cur.Epoch != expectedEpoch {
		return Run{}, fmt.Errorf("%w: got %d, current %d", ErrStaleEpoch, expectedEpoch, cur.Epoch)
	}
	return cur, nil
}

func canTransitionRun(from, to RunStatus) bool {
	switch from {
	case RunStatusQueued:
		return to == RunStatusRunning || to == RunStatusAborted || to == RunStatusFailed
	case RunStatusRunning:
		return to == RunStatusCompleted || to == RunStatusAborted || to == RunStatusFailed
	default:
		return false
	}
}

func canTransitionAction(from, to ActionState, sideEffect bool) bool {
	switch from {
	case ActionStatePending:
		return to == ActionStateRunning || to == ActionStateBlocked
	case ActionStateRunning:
		if to == ActionStateRunning {
			return !sideEffect
		}
		return to == ActionStateAccepted || to == ActionStateBlocked || to == ActionStateUnknown
	case ActionStateUnknown:
		return to == ActionStateAccepted || to == ActionStateBlocked
	default:
		return false
	}
}

func scanRun(s rowScanner) (Run, error) {
	var r Run
	var parentRunID, stopReason, startedRaw, finishedRaw sql.NullString
	var statusStr, usageRaw, meta, created, updt string
	if err := s.Scan(
		&r.ID, &r.SessionID, &parentRunID, &r.ToolProfile, &statusStr, &r.CurrentStep, &r.Epoch,
		&stopReason, &r.ErrorMessage, &usageRaw, &meta, &startedRaw, &created, &updt, &finishedRaw,
	); err != nil {
		return Run{}, err
	}
	r.ParentRunID, r.Status, r.StopReason, r.Metadata = parentRunID.String, RunStatus(statusStr), model.StopReason(stopReason.String), json.RawMessage(meta)
	if err := json.Unmarshal([]byte(usageRaw), &r.UsageTotal); err != nil {
		return Run{}, fmt.Errorf("unmarshal usage_total: %w", err)
	}
	if err := parseCreatedUpdated(created, updt, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return Run{}, err
	}
	var err error
	if r.StartedAt, err = parseTimePtr(startedRaw); err != nil {
		return Run{}, err
	}
	r.FinishedAt, err = parseTimePtr(finishedRaw)
	return r, err
}

func scanMessage(s rowScanner) (StoredMessage, error) {
	var m StoredMessage
	var runID, usageNS sql.NullString
	var costNF sql.NullFloat64
	var roleStr, contentRaw, wireStr, thinkStr, stopStr, costStatusStr, meta, created string
	if err := s.Scan(
		&m.ID, &m.SessionID, &m.Seq, &runID, &m.StepNo, &roleStr, &contentRaw, &m.Provider,
		&wireStr, &m.Model, &thinkStr, &stopStr, &m.ErrorMessage, &usageNS, &costNF,
		&costStatusStr, &meta, &created,
	); err != nil {
		return StoredMessage{}, err
	}
	m.RunID, m.Role, m.WireAPI = runID.String, model.Role(roleStr), model.WireAPI(wireStr)
	m.ThinkingLevel, m.StopReason, m.Metadata = model.ThinkingLevel(thinkStr), model.StopReason(stopStr), json.RawMessage(meta)
	if err := json.Unmarshal([]byte(contentRaw), &m.Content); err != nil {
		return StoredMessage{}, fmt.Errorf("unmarshal message content: %w", err)
	}
	if usageNS.Valid && usageNS.String != "" {
		var u model.Usage
		if err := json.Unmarshal([]byte(usageNS.String), &u); err != nil {
			return StoredMessage{}, fmt.Errorf("unmarshal message usage: %w", err)
		}
		m.Usage = &u
	}
	m.Cost.Status = model.CostStatus(costStatusStr)
	if costNF.Valid {
		v := costNF.Float64
		m.Cost.CostUSD = &v
	}
	var err error
	m.CreatedAt, err = parseTime(created)
	return m, err
}

func scanAction(s rowScanner) (Action, error) {
	var a Action
	var sideEffectInt, resultIsErrorInt int
	var argsRaw, stateStr, resultMetaRaw, created, updated string
	var resultMediaNS, startedRaw, finishedRaw sql.NullString
	if err := s.Scan(
		&a.ID, &a.RunID, &a.SessionID, &a.MessageID, &a.StepNo, &a.ActionIndex,
		&a.ToolUseID, &a.ToolName, &a.ResolvedTarget, &argsRaw, &sideEffectInt,
		&stateStr, &a.ResultSummary, &a.ErrorMessage,
		&a.ResultContent, &resultIsErrorInt, &resultMediaNS, &resultMetaRaw,
		&a.BlobPath, &a.EditDiffRef, &startedRaw, &finishedRaw, &created, &updated,
	); err != nil {
		return Action{}, err
	}
	a.ArgsJSON, a.SideEffect, a.State, a.ResultIsError = json.RawMessage(argsRaw), sideEffectInt == 1, ActionState(stateStr), resultIsErrorInt == 1
	if resultMediaNS.Valid && resultMediaNS.String != "" {
		var media model.Media
		if err := json.Unmarshal([]byte(resultMediaNS.String), &media); err != nil {
			return Action{}, fmt.Errorf("unmarshal action result_media: %w", err)
		}
		a.ResultMedia = &media
	}
	if resultMetaRaw != "" && resultMetaRaw != "{}" {
		var meta map[string]string
		if err := json.Unmarshal([]byte(resultMetaRaw), &meta); err != nil {
			return Action{}, fmt.Errorf("unmarshal action result_metadata: %w", err)
		}
		if len(meta) > 0 {
			a.ResultMetadata = meta
		}
	}
	var err error
	if a.StartedAt, err = parseTimePtr(startedRaw); err != nil {
		return Action{}, err
	}
	if a.FinishedAt, err = parseTimePtr(finishedRaw); err != nil {
		return Action{}, err
	}
	return a, parseCreatedUpdated(created, updated, &a.CreatedAt, &a.UpdatedAt)
}
