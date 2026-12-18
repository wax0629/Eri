package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
)

const (
	// ToolNameTask is the canonical tool name for the standard task tool.
	ToolNameTask = "task"

	// TargetPrefixTask is the canonical ResolvedTarget prefix for background task actions.
	TargetPrefixTask = "task:"

	maxTaskListCommandBytes   = 80
	maxTaskStatusCommandBytes = 256
)

// TaskStatus represents the lifecycle state of a shell command or background task.
type TaskStatus string

const (
	// TaskStatusRunning indicates the task is still executing in the background.
	TaskStatusRunning TaskStatus = "running"
	// TaskStatusExited indicates the task exited cleanly.
	TaskStatusExited TaskStatus = "exited"
	// TaskStatusFailed indicates the task terminated with a non-zero exit code or execution failure.
	TaskStatusFailed TaskStatus = "failed"
	// TaskStatusStopped indicates the task was explicitly terminated or reaped.
	TaskStatusStopped TaskStatus = "stopped"
	// TaskStatusTimedOut indicates the task exceeded its total execution timeout.
	TaskStatusTimedOut TaskStatus = "timed_out"
)

// IsValid reports whether s is a defined TaskStatus value.
func (s TaskStatus) IsValid() bool {
	switch s {
	case TaskStatusRunning, TaskStatusExited, TaskStatusFailed, TaskStatusStopped, TaskStatusTimedOut:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s represents a completed or terminated task state.
func (s TaskStatus) IsTerminal() bool {
	return s == TaskStatusExited || s == TaskStatusFailed || s == TaskStatusStopped || s == TaskStatusTimedOut
}

// TaskAction identifies an operation supported by TaskTool.
type TaskAction string

const (
	// TaskActionList lists tasks scoped to the active session.
	TaskActionList TaskAction = "list"
	// TaskActionStatus inspects the latest snapshot of a single task.
	TaskActionStatus TaskAction = "status"
	// TaskActionOutput reads an incremental byte-offset slice of a task's output.
	TaskActionOutput TaskAction = "output"
	// TaskActionInput writes data to a running task's stdin.
	TaskActionInput TaskAction = "input"
	// TaskActionStop stops a running task.
	TaskActionStop TaskAction = "stop"
	// TaskActionWait suspends the current Run until a running background task completes.
	TaskActionWait TaskAction = "wait"
)

// IsValid reports whether a is a supported TaskAction.
func (a TaskAction) IsValid() bool {
	switch a {
	case TaskActionList, TaskActionStatus, TaskActionOutput, TaskActionInput, TaskActionStop, TaskActionWait:
		return true
	default:
		return false
	}
}

// IsReadOnly reports whether a is a pure observation action (list, status, output, wait).
func (a TaskAction) IsReadOnly() bool {
	return a == TaskActionList || a == TaskActionStatus || a == TaskActionOutput || a == TaskActionWait
}

var (
	// ErrInvalidTaskRequest indicates malformed or invalid arguments passed to TaskTool.
	ErrInvalidTaskRequest = errors.New("invalid task arguments")
	// ErrTaskNotFound indicates the requested background task does not exist.
	ErrTaskNotFound = fmt.Errorf("%w: task not found", ErrNotFound)
	// ErrTaskNotRunning indicates an operation (such as stdin input) targeted a non-running task.
	ErrTaskNotRunning = errors.New("task is not running")
)

var taskToolSchema = []byte(`{"type":"object","properties":{"action":{"type":"string","enum":["list","status","output","input","stop","wait"],"description":"Task management action: list (list session tasks), status (inspect one task), output (read incremental task output), input (write to running task stdin), stop (terminate a running task), or wait (suspend the current run and resume automatically when a running task finishes)."},"task_id":{"type":"string","description":"Target task identifier. Required for status, output, input, stop, and wait; omit for list."},"offset":{"type":"integer","minimum":0,"description":"Optional 0-based byte offset for action=\"output\" incremental reads."},"limit_bytes":{"type":"integer","minimum":1,"description":"Optional maximum bytes to return for action=\"output\"."},"data":{"type":"string","description":"Text payload to write to stdin for action=\"input\"."},"append_newline":{"type":"boolean","default":true,"description":"Optional flag for action=\"input\" (defaults to true): appends a trailing newline when not already present."},"include_finished":{"type":"boolean","default":false,"description":"Optional flag for action=\"list\" (defaults to false): include completed, failed, stopped, and timed-out tasks."}},"required":["action"],"additionalProperties":false}`)

// TaskInfo is a process-implementation-agnostic snapshot of a managed background task.
type TaskInfo struct {
	TaskID      string     `json:"task_id"`
	Kind        string     `json:"kind,omitempty"`
	SessionID   string     `json:"session_id,omitempty"`
	RunID       string     `json:"run_id,omitempty"`
	ActionID    string     `json:"action_id,omitempty"`
	Command     string     `json:"command,omitempty"`
	Cwd         string     `json:"cwd,omitempty"`
	Status      TaskStatus `json:"status"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	Daemon      bool       `json:"daemon,omitempty"`
	StartedAt   time.Time  `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	DurationMs  int64      `json:"duration_ms,omitempty"`
	OutputBytes int64      `json:"output_bytes,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// ListTasksRequest filters background tasks visible to a session.
type ListTasksRequest struct {
	SessionID       string `json:"session_id,omitempty"`
	IncludeFinished bool   `json:"include_finished,omitempty"`
}

// ListTasksResult returns matching background task snapshots.
type ListTasksResult struct {
	Tasks []TaskInfo `json:"tasks"`
}

// GetTaskRequest identifies a single background task to inspect.
type GetTaskRequest struct {
	SessionID string `json:"session_id,omitempty"`
	TaskID    string `json:"task_id"`
}

// ReadTaskOutputRequest requests an incremental byte-offset slice of a task's output.
// When truncating a non-EOF chunk at LimitBytes, implementations should align the cut
// to a UTF-8 rune boundary (advancing at least one complete rune when a single rune
// exceeds LimitBytes) and compute NextOffset from the actual bytes returned.
type ReadTaskOutputRequest struct {
	SessionID  string `json:"session_id,omitempty"`
	TaskID     string `json:"task_id"`
	Offset     int64  `json:"offset,omitempty"`      // 0-based byte offset; >= 0.
	LimitBytes int    `json:"limit_bytes,omitempty"` // <= 0 uses manager default.
}

// ReadTaskOutputResult returns an incremental output slice and continuation cursor.
// Non-EOF chunks must be UTF-8 rune-boundary safe, with NextOffset equal to Offset
// plus the actual byte length returned.
type ReadTaskOutputResult struct {
	TaskID     string     `json:"task_id"`
	Status     TaskStatus `json:"status,omitempty"`
	Output     string     `json:"output,omitempty"`
	Offset     int64      `json:"offset"`
	NextOffset int64      `json:"next_offset"`
	TotalBytes int64      `json:"total_bytes"`
	EOF        bool       `json:"eof"`
	Truncated  bool       `json:"truncated,omitempty"`
}

// WriteTaskInputRequest writes text data to a running task's stdin.
type WriteTaskInputRequest struct {
	SessionID string `json:"session_id,omitempty"`
	TaskID    string `json:"task_id"`
	Data      string `json:"data"`
}

// WriteTaskInputResult reports bytes written to a task's stdin.
// When WriteTaskInput returns err == nil, implementations must populate BytesWritten
// with the actual number of bytes written; TaskTool reports it verbatim without fallback.
type WriteTaskInputResult struct {
	TaskID       string     `json:"task_id"`
	Status       TaskStatus `json:"status,omitempty"`
	BytesWritten int        `json:"bytes_written"`
}

// StopTaskRequest requests termination of a background task.
type StopTaskRequest struct {
	SessionID string `json:"session_id,omitempty"`
	TaskID    string `json:"task_id"`
}

// BackgroundTaskManager abstracts observation and control of background tasks for TaskTool.
// Its contract stays decoupled from OS-specific process internals so future automation
// subsystems (e.g. Slice 3B) can share the same management entry point.
type BackgroundTaskManager interface {
	ListTasks(ctx context.Context, req ListTasksRequest) (ListTasksResult, error)
	GetTask(ctx context.Context, req GetTaskRequest) (TaskInfo, error)
	ReadTaskOutput(ctx context.Context, req ReadTaskOutputRequest) (ReadTaskOutputResult, error)
	WriteTaskInput(ctx context.Context, req WriteTaskInputRequest) (WriteTaskInputResult, error)
	StopTask(ctx context.Context, req StopTaskRequest) (TaskInfo, error)
}

// TaskTool implements the model-visible standard "task" tool (core.Tool + core.CallClassifier).
//
// SideEffect semantics:
//   - Static SideEffect() returns core.SideEffectUnknown so ToolProfileReadOnly and
//     ToolProfileDream remain conservative by default and can explicitly allow read-only
//     inspection via core.WithAllowReadOnlyUnknown("task").
//   - ClassifyCall refines each call by action: list/status/output resolve to
//     core.SideEffectReadOnly (allowing concurrent execution and safe crash-recovery rerun),
//     while input/stop resolve to core.SideEffectMutating (strict serial execution, no rerun,
//     blocked under readonly/dream profiles).
type TaskTool struct {
	tasks BackgroundTaskManager
}

var (
	_ core.Tool           = (*TaskTool)(nil)
	_ core.CallClassifier = (*TaskTool)(nil)
)

// NewTaskTool constructs a standard task tool backed by tasks.
// A nil manager returns structured capability_unavailable results without panicking.
func NewTaskTool(tasks BackgroundTaskManager) *TaskTool {
	return &TaskTool{tasks: tasks}
}

// Name returns "task".
func (t *TaskTool) Name() string { return ToolNameTask }

// Description returns the model-facing description of the task tool.
func (t *TaskTool) Description() string {
	return "Inspect and manage background tasks started in the current session. Read-only actions: list (enumerate tasks), status (inspect one task), output (read incremental byte-offset output), and wait (suspend the current run and resume automatically when a running background task finishes). Mutating actions: input (write to a running task's stdin) and stop (terminate a running task)."
}

// Schema returns a cloned copy of the task tool's JSON Schema.
func (t *TaskTool) Schema() json.RawMessage { return bytes.Clone(taskToolSchema) }

// SideEffect returns core.SideEffectUnknown; per-call side effects are classified in ClassifyCall.
func (t *TaskTool) SideEffect() core.SideEffect { return core.SideEffectUnknown }

type taskInput struct {
	Action          TaskAction `json:"action"`
	TaskID          string     `json:"task_id,omitempty"`
	Offset          *int64     `json:"offset,omitempty"`
	LimitBytes      *int       `json:"limit_bytes,omitempty"`
	Data            *string    `json:"data,omitempty"`
	AppendNewline   *bool      `json:"append_newline,omitempty"`
	IncludeFinished *bool      `json:"include_finished,omitempty"`
}

func parseTaskTarget(raw json.RawMessage) (taskInput, core.CallMetadata, error) {
	var in taskInput
	if err := decodeStrictJSONObject(raw, &in, ErrInvalidTaskRequest); err != nil {
		return taskInput{}, core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	if !in.Action.IsValid() {
		return taskInput{}, core.CallMetadata{SideEffect: core.SideEffectUnknown}, fmt.Errorf("%w: unsupported action %q (expected list, status, output, input, stop, or wait)", ErrInvalidTaskRequest, in.Action)
	}

	if in.Action == TaskActionList {
		if in.TaskID != "" {
			return taskInput{}, core.CallMetadata{SideEffect: core.SideEffectUnknown}, fmt.Errorf("%w: task_id must not be set for action %q", ErrInvalidTaskRequest, in.Action)
		}
		return in, core.CallMetadata{
			ResolvedTarget: TargetPrefixTask + string(TaskActionList),
			SideEffect:     core.SideEffectReadOnly,
		}, nil
	}

	if err := validateTaskID(in.TaskID); err != nil {
		return taskInput{}, core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}

	se := core.SideEffectMutating
	if in.Action.IsReadOnly() {
		se = core.SideEffectReadOnly
	}
	return in, core.CallMetadata{
		ResolvedTarget: fmt.Sprintf("%s%s:%s", TargetPrefixTask, in.TaskID, in.Action),
		SideEffect:     se,
	}, nil
}

func validateTaskActionParams(in taskInput) error {
	if in.Action != TaskActionList && in.IncludeFinished != nil {
		return fmt.Errorf("%w: include_finished is only valid for action %q", ErrInvalidTaskRequest, TaskActionList)
	}
	if in.Action != TaskActionOutput {
		if in.Offset != nil {
			return fmt.Errorf("%w: offset is only valid for action %q", ErrInvalidTaskRequest, TaskActionOutput)
		}
		if in.LimitBytes != nil {
			return fmt.Errorf("%w: limit_bytes is only valid for action %q", ErrInvalidTaskRequest, TaskActionOutput)
		}
	} else {
		if in.Offset != nil && *in.Offset < 0 {
			return fmt.Errorf("%w: offset must be >= 0, got %d", ErrInvalidTaskRequest, *in.Offset)
		}
		if in.LimitBytes != nil && *in.LimitBytes <= 0 {
			return fmt.Errorf("%w: limit_bytes must be >= 1, got %d", ErrInvalidTaskRequest, *in.LimitBytes)
		}
	}
	if in.Action != TaskActionInput {
		if in.Data != nil {
			return fmt.Errorf("%w: data is only valid for action %q", ErrInvalidTaskRequest, TaskActionInput)
		}
		if in.AppendNewline != nil {
			return fmt.Errorf("%w: append_newline is only valid for action %q", ErrInvalidTaskRequest, TaskActionInput)
		}
	} else {
		if in.Data == nil {
			return fmt.Errorf("%w: data is required for action %q", ErrInvalidTaskRequest, TaskActionInput)
		}
		appendNL := in.AppendNewline == nil || *in.AppendNewline
		if *in.Data == "" && !appendNL {
			return fmt.Errorf("%w: data must not be empty when append_newline is false", ErrInvalidTaskRequest)
		}
	}
	return nil
}

func validateTaskID(taskID string) error {
	if taskID == "" {
		return fmt.Errorf("%w: task_id is required", ErrInvalidTaskRequest)
	}
	if !utf8.ValidString(taskID) {
		return fmt.Errorf("%w: task_id must be valid UTF-8", ErrInvalidTaskRequest)
	}
	for _, r := range taskID {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: task_id %q must not contain whitespace or control characters", ErrInvalidTaskRequest, taskID)
		}
	}
	if strings.ContainsAny(taskID, `:/\`) {
		return fmt.Errorf("%w: invalid task_id %q", ErrInvalidTaskRequest, taskID)
	}
	return nil
}

// ClassifyCall resolves the canonical target ("task:list" or "task:<task_id>:<action>")
// and classifies read-only actions (list/status/output) vs mutating actions (input/stop).
func (t *TaskTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	_, meta, err := parseTaskTarget(call.Input)
	if err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	return meta, nil
}

// Execute validates the action and arguments, dispatches to BackgroundTaskManager,
// and returns structured text and Metadata.
func (t *TaskTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.Result{}, err
	}
	in, meta, err := parseTaskTarget(call.Input)
	if err != nil {
		return errorResult("invalid_arguments", "", fmt.Sprintf("invalid task arguments: %v", err)), nil
	}
	if err := validateTaskActionParams(in); err != nil {
		return errorResult("invalid_arguments", meta.ResolvedTarget, fmt.Sprintf("invalid task arguments: %v", err), "action", string(in.Action)), nil
	}
	if t.tasks == nil {
		return errorResult(
			"capability_unavailable",
			meta.ResolvedTarget,
			fmt.Sprintf("background task manager is not configured in this runtime; cannot perform %s", meta.ResolvedTarget),
			"action", string(in.Action),
		), nil
	}

	switch in.Action {
	case TaskActionList:
		return t.execList(ctx, call, in, meta.ResolvedTarget)
	case TaskActionStatus:
		return t.execStatus(ctx, call, in, meta.ResolvedTarget)
	case TaskActionOutput:
		return t.execOutput(ctx, call, in, meta.ResolvedTarget)
	case TaskActionInput:
		return t.execInput(ctx, call, in, meta.ResolvedTarget)
	case TaskActionStop:
		return t.execStop(ctx, call, in, meta.ResolvedTarget)
	case TaskActionWait:
		return t.execWait(ctx, call, in, meta.ResolvedTarget)
	default:
		return errorResult("invalid_arguments", meta.ResolvedTarget, fmt.Sprintf("unsupported task action %q", in.Action)), nil
	}
}

func (t *TaskTool) execList(ctx context.Context, call core.Call, in taskInput, target string) (core.Result, error) {
	includeFinished := in.IncludeFinished != nil && *in.IncludeFinished
	res, err := t.tasks.ListTasks(ctx, ListTasksRequest{
		SessionID:       call.SessionID,
		IncludeFinished: includeFinished,
	})
	if err != nil {
		return handleTaskError(ctx, in.Action, target, err)
	}

	meta := map[string]string{
		"action":           string(TaskActionList),
		"target":           target,
		"count":            strconv.Itoa(len(res.Tasks)),
		"include_finished": strconv.FormatBool(includeFinished),
	}

	var b strings.Builder
	b.WriteString("action: list\n")
	fmt.Fprintf(&b, "target: %s\n", target)
	fmt.Fprintf(&b, "count: %d\n", len(res.Tasks))
	fmt.Fprintf(&b, "include_finished: %t", includeFinished)
	if len(res.Tasks) == 0 {
		if includeFinished {
			b.WriteString("\n(no tasks)")
		} else {
			b.WriteString("\n(no running tasks; pass include_finished=true to include completed tasks)")
		}
		return core.Result{Output: b.String(), Metadata: meta}, nil
	}

	b.WriteString("\n---")
	for i := range res.Tasks {
		info := res.Tasks[i]
		fmt.Fprintf(&b, "\n- task_id=%s status=%s daemon=%t", info.TaskID, info.Status, info.Daemon)
		if info.Kind != "" {
			fmt.Fprintf(&b, " kind=%s", info.Kind)
		}
		if info.ExitCode != nil {
			fmt.Fprintf(&b, " exit_code=%d", *info.ExitCode)
		}
		if info.DurationMs > 0 {
			fmt.Fprintf(&b, " duration_ms=%d", info.DurationMs)
		}
		if info.OutputBytes > 0 {
			fmt.Fprintf(&b, " output_bytes=%d", info.OutputBytes)
		}
		if info.Cwd != "" {
			fmt.Fprintf(&b, " cwd=%q", info.Cwd)
		}
		if info.Command != "" {
			fmt.Fprintf(&b, " command=%q", compactCommandPreview(info.Command, maxTaskListCommandBytes))
		}
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *TaskTool) execStatus(ctx context.Context, call core.Call, in taskInput, target string) (core.Result, error) {
	info, err := t.tasks.GetTask(ctx, GetTaskRequest{
		SessionID: call.SessionID,
		TaskID:    in.TaskID,
	})
	if err != nil {
		return handleTaskError(ctx, in.Action, target, err)
	}
	return formatTaskInfoResult(TaskActionStatus, target, in.TaskID, info), nil
}

func (t *TaskTool) execOutput(ctx context.Context, call core.Call, in taskInput, target string) (core.Result, error) {
	req := ReadTaskOutputRequest{
		SessionID: call.SessionID,
		TaskID:    in.TaskID,
	}
	if in.Offset != nil {
		req.Offset = *in.Offset
	}
	if in.LimitBytes != nil {
		req.LimitBytes = *in.LimitBytes
	}

	res, err := t.tasks.ReadTaskOutput(ctx, req)
	if err != nil {
		return handleTaskError(ctx, in.Action, target, err)
	}

	taskID := cmp.Or(res.TaskID, in.TaskID)
	meta := map[string]string{
		"action":      string(TaskActionOutput),
		"target":      target,
		"task_id":     taskID,
		"offset":      strconv.FormatInt(res.Offset, 10),
		"next_offset": strconv.FormatInt(res.NextOffset, 10),
		"total_bytes": strconv.FormatInt(res.TotalBytes, 10),
		"eof":         strconv.FormatBool(res.EOF),
		"truncated":   strconv.FormatBool(res.Truncated),
	}
	if res.Status != "" {
		meta["status"] = string(res.Status)
	}

	var b strings.Builder
	b.WriteString("action: output\n")
	fmt.Fprintf(&b, "target: %s\n", target)
	fmt.Fprintf(&b, "task_id: %s", taskID)
	if res.Status != "" {
		fmt.Fprintf(&b, "\nstatus: %s", res.Status)
	}
	fmt.Fprintf(&b, "\nbytes: %d-%d / %d", res.Offset, res.NextOffset, res.TotalBytes)
	var notes []string
	switch {
	case res.Truncated && !res.EOF && res.NextOffset < res.TotalBytes:
		notes = append(notes, fmt.Sprintf("truncated; pass offset=%d to continue", res.NextOffset))
	case res.Truncated && !res.EOF:
		notes = append(notes, fmt.Sprintf("truncated; pass offset=%d to read more output", res.NextOffset))
	case res.Truncated:
		notes = append(notes, "truncated")
	}
	if res.EOF {
		notes = append(notes, "eof")
	} else if !res.Truncated && res.Status == TaskStatusRunning {
		notes = append(notes, fmt.Sprintf("running; pass offset=%d to read new output", res.NextOffset))
	}
	if len(notes) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(notes, "; "))
	}
	if res.Output != "" {
		b.WriteString("\n---\n")
		b.WriteString(res.Output)
	} else {
		b.WriteString("\noutput: (no new output)")
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *TaskTool) execInput(ctx context.Context, call core.Call, in taskInput, target string) (core.Result, error) {
	appendNewline := in.AppendNewline == nil || *in.AppendNewline
	payload := *in.Data
	if appendNewline && !strings.HasSuffix(payload, "\n") {
		payload += "\n"
	}

	res, err := t.tasks.WriteTaskInput(ctx, WriteTaskInputRequest{
		SessionID: call.SessionID,
		TaskID:    in.TaskID,
		Data:      payload,
	})
	if err != nil {
		return handleTaskError(ctx, in.Action, target, err)
	}

	taskID := cmp.Or(res.TaskID, in.TaskID)
	written := res.BytesWritten

	meta := map[string]string{
		"action":         string(TaskActionInput),
		"target":         target,
		"task_id":        taskID,
		"bytes_written":  strconv.Itoa(written),
		"append_newline": strconv.FormatBool(appendNewline),
	}
	if res.Status != "" {
		meta["status"] = string(res.Status)
	}

	var b strings.Builder
	b.WriteString("action: input\n")
	fmt.Fprintf(&b, "target: %s\n", target)
	fmt.Fprintf(&b, "task_id: %s", taskID)
	if res.Status != "" {
		fmt.Fprintf(&b, "\nstatus: %s", res.Status)
	}
	fmt.Fprintf(&b, "\nbytes_written: %d", written)
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *TaskTool) execStop(ctx context.Context, call core.Call, in taskInput, target string) (core.Result, error) {
	info, err := t.tasks.StopTask(ctx, StopTaskRequest{
		SessionID: call.SessionID,
		TaskID:    in.TaskID,
	})
	if err != nil {
		return handleTaskError(ctx, in.Action, target, err)
	}
	if info.Status == "" {
		info.Status = TaskStatusStopped
	}
	return formatTaskInfoResult(TaskActionStop, target, in.TaskID, info), nil
}

func (t *TaskTool) execWait(ctx context.Context, call core.Call, in taskInput, target string) (core.Result, error) {
	info, err := t.tasks.GetTask(ctx, GetTaskRequest{
		SessionID: call.SessionID,
		TaskID:    in.TaskID,
	})
	if err != nil {
		return handleTaskError(ctx, in.Action, target, err)
	}

	res := formatTaskInfoResult(TaskActionWait, target, in.TaskID, info)
	if info.Status.IsTerminal() {
		res.Metadata["waiting"] = "false"
		res.Output += "\nwaiting: false"
		return res, nil
	}

	taskID := cmp.Or(info.TaskID, in.TaskID)
	res.WaitForTaskID = taskID
	res.Metadata["waiting"] = "true"
	res.Metadata[core.MetadataKeyWaitForTaskID] = taskID
	res.Output += "\nwaiting: true\nnote: run suspended until background task finishes"
	return res, nil
}

func formatTaskInfoResult(action TaskAction, target, reqTaskID string, info TaskInfo) core.Result {
	taskID := cmp.Or(info.TaskID, reqTaskID)
	meta := map[string]string{
		"action":  string(action),
		"target":  target,
		"task_id": taskID,
		"daemon":  strconv.FormatBool(info.Daemon),
	}
	if info.Status != "" {
		meta["status"] = string(info.Status)
	}
	if info.Kind != "" {
		meta["kind"] = info.Kind
	}
	if info.ExitCode != nil {
		meta["exit_code"] = strconv.Itoa(*info.ExitCode)
	}
	if info.DurationMs > 0 || info.Status.IsTerminal() {
		meta["duration_ms"] = strconv.FormatInt(info.DurationMs, 10)
	}
	if info.OutputBytes > 0 {
		meta["output_bytes"] = strconv.FormatInt(info.OutputBytes, 10)
	}
	if info.Cwd != "" {
		meta["cwd"] = info.Cwd
	}
	if info.Error != "" {
		meta["error"] = info.Error
	}

	var b strings.Builder
	fmt.Fprintf(&b, "action: %s\n", action)
	fmt.Fprintf(&b, "target: %s\n", target)
	fmt.Fprintf(&b, "task_id: %s", taskID)
	if info.Status != "" {
		fmt.Fprintf(&b, "\nstatus: %s", info.Status)
	}
	if info.Kind != "" {
		fmt.Fprintf(&b, "\nkind: %s", info.Kind)
	}
	fmt.Fprintf(&b, "\ndaemon: %t", info.Daemon)
	if info.ExitCode != nil {
		fmt.Fprintf(&b, "\nexit_code: %d", *info.ExitCode)
	}
	if info.DurationMs > 0 || info.Status.IsTerminal() {
		fmt.Fprintf(&b, "\nduration_ms: %d", info.DurationMs)
	}
	if info.OutputBytes > 0 {
		fmt.Fprintf(&b, "\noutput_bytes: %d", info.OutputBytes)
	}
	if info.Cwd != "" {
		fmt.Fprintf(&b, "\ncwd: %s", info.Cwd)
	}
	if !info.StartedAt.IsZero() {
		fmt.Fprintf(&b, "\nstarted_at: %s", info.StartedAt.UTC().Format(time.RFC3339))
	}
	if info.FinishedAt != nil && !info.FinishedAt.IsZero() {
		fmt.Fprintf(&b, "\nfinished_at: %s", info.FinishedAt.UTC().Format(time.RFC3339))
	}
	if info.Command != "" {
		fmt.Fprintf(&b, "\ncommand: %s", compactCommandPreview(info.Command, maxTaskStatusCommandBytes))
	}
	if info.Error != "" {
		fmt.Fprintf(&b, "\nerror: %s", info.Error)
	}

	return core.Result{Output: b.String(), Metadata: meta}
}

func handleTaskError(ctx context.Context, action TaskAction, target string, err error) (core.Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return core.Result{}, ctxErr
	}
	switch {
	case errors.Is(err, ErrCapabilityUnavailable):
		return errorResult("capability_unavailable", target, fmt.Sprintf("background task manager is unavailable for %s: %v", target, err), "action", string(action)), nil
	case errors.Is(err, ErrTaskNotFound), errors.Is(err, ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return errorResult("not_found", target, fmt.Sprintf("task %s was not found: %v; call task with action=\"list\" and include_finished=true to see available tasks", target, err), "action", string(action)), nil
	case errors.Is(err, ErrTaskNotRunning):
		return errorResult("not_running", target, fmt.Sprintf("task %s is not running: %v; call task with action=\"status\" or action=\"output\" to inspect its final state", target, err), "action", string(action)), nil
	case errors.Is(err, ErrInvalidTaskRequest):
		return errorResult("invalid_arguments", target, fmt.Sprintf("invalid task arguments for %s: %v", target, err), "action", string(action)), nil
	default:
		return errorResult("task_failed", target, fmt.Sprintf("task %s failed for %s: %v", action, target, err), "action", string(action)), nil
	}
}
