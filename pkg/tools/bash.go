package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
)

const (
	// ToolNameBash is the canonical tool name for the standard bash tool.
	ToolNameBash = "bash"

	// TargetPrefixBash is the canonical ResolvedTarget prefix for shell commands ("bash:<cmd>").
	TargetPrefixBash = "bash:"
	// TargetPrefixBashDaemon is the canonical ResolvedTarget prefix for daemon shell commands ("bash:daemon:<cmd>").
	TargetPrefixBashDaemon = "bash:daemon:"

	maxBashTargetCommandBytes = 96
)

var (
	// ErrInvalidCommand indicates malformed or invalid arguments passed to BashTool.
	ErrInvalidCommand = errors.New("invalid bash arguments")
	// ErrWorkspaceMissing indicates the session's bound workspace directory does not exist on disk.
	ErrWorkspaceMissing = errors.New("workspace directory missing")
	// ErrDedicatedWorkspaceMissing indicates a session's dedicated directory or managed worktree
	// is missing on disk; bash execution must never fall back to project default or scratch (#5 §3.2 #3).
	ErrDedicatedWorkspaceMissing = fmt.Errorf("%w: dedicated workspace missing", ErrWorkspaceMissing)
)

var bashToolSchema = []byte(`{"type":"object","properties":{"command":{"type":"string","description":"Shell command to execute in the session working directory."},"description":{"type":"string","description":"Optional short 3-10 word summary of what this command does for UI display (e.g. 'Run web lint and unit tests')."},"cwd":{"type":"string","description":"Optional working directory override (relative to the session working directory, absolute, or ~/ path)."},"foreground_timeout_ms":{"type":"integer","minimum":1,"description":"Optional maximum milliseconds to wait in the foreground before auto-backgrounding the running command (independent of overall timeout_ms)."},"timeout_ms":{"type":"integer","minimum":1,"description":"Optional maximum total execution time in milliseconds before terminating the process group (no default limit when daemon is true)."},"daemon":{"type":"boolean","description":"Set true for long-lived preview or dev server commands that should stay running across Run completion or abort until explicitly stopped or the session is archived."}},"required":["command"],"additionalProperties":false}`)

// RunBashRequest describes a shell command execution scoped to a session, run, and action.
type RunBashRequest struct {
	SessionID           string `json:"session_id,omitempty"`
	RunID               string `json:"run_id,omitempty"`
	ActionID            string `json:"action_id,omitempty"`
	Command             string `json:"command"`
	Cwd                 string `json:"cwd,omitempty"`
	ForegroundTimeoutMs int    `json:"foreground_timeout_ms,omitempty"` // <= 0 uses executor default.
	TimeoutMs           int    `json:"timeout_ms,omitempty"`            // <= 0 uses executor default (no default limit when Daemon is true).
	Daemon              bool   `json:"daemon,omitempty"`
}

// RunBashResult reports either a completed foreground command or an auto-backgrounded running task.
type RunBashResult struct {
	TaskID       string     `json:"task_id,omitempty"`
	Status       TaskStatus `json:"status"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	Output       string     `json:"output,omitempty"`
	OutputOffset int64      `json:"output_offset,omitempty"`
	NextOffset   int64      `json:"next_offset,omitempty"`
	TotalBytes   int64      `json:"total_bytes,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
	DurationMs   int64      `json:"duration_ms,omitempty"`
	Cwd          string     `json:"cwd,omitempty"`
	Backgrounded bool       `json:"backgrounded,omitempty"`
	Daemon       bool       `json:"daemon,omitempty"`
	BlobActionID string     `json:"blob_action_id,omitempty"`
}

// CommandExecutor executes shell commands on behalf of BashTool.
// Hosts wire a concrete implementation (such as workspace.ProcessManager) in Layer 5.
type CommandExecutor interface {
	RunBash(ctx context.Context, req RunBashRequest) (RunBashResult, error)
}

// BashTool implements the model-visible standard "bash" tool (core.Tool + core.CallClassifier).
// It is stateless and safe for concurrent calls; mutating scheduling is enforced by core.
type BashTool struct {
	executor CommandExecutor
}

var (
	_ core.Tool           = (*BashTool)(nil)
	_ core.CallClassifier = (*BashTool)(nil)
)

// NewBashTool constructs a standard bash tool backed by executor.
// A nil executor returns structured capability_unavailable results without panicking.
func NewBashTool(executor CommandExecutor) *BashTool {
	return &BashTool{executor: executor}
}

// Name returns "bash".
func (t *BashTool) Name() string { return ToolNameBash }

// Description returns the model-facing description of the bash tool.
func (t *BashTool) Description() string {
	return "Execute a shell command in the session working directory (or an optional cwd override). Short commands finish synchronously and return status, exit_code, duration_ms, cwd, and combined output. Commands exceeding foreground_timeout_ms automatically transition to background tasks and return a task_id for follow-up inspection, stdin input, or stopping via the task tool. Set daemon=true for long-lived preview or dev servers."
}

// Schema returns a cloned copy of the bash tool's JSON Schema.
func (t *BashTool) Schema() json.RawMessage { return bytes.Clone(bashToolSchema) }

// SideEffect returns core.SideEffectMutating.
func (t *BashTool) SideEffect() core.SideEffect { return core.SideEffectMutating }

type bashInput struct {
	Command             string `json:"command"`
	Description         string `json:"description,omitempty"`
	Cwd                 string `json:"cwd,omitempty"`
	ForegroundTimeoutMs *int   `json:"foreground_timeout_ms,omitempty"`
	TimeoutMs           *int   `json:"timeout_ms,omitempty"`
	Daemon              bool   `json:"daemon,omitempty"`
}

func parseBashInput(raw json.RawMessage) (bashInput, string, error) {
	var in bashInput
	if err := decodeStrictJSONObject(raw, &in, ErrInvalidCommand); err != nil {
		return bashInput{}, "", err
	}
	if strings.ContainsRune(in.Command, 0) {
		return bashInput{}, "", fmt.Errorf("%w: command must not contain NUL bytes", ErrInvalidCommand)
	}
	if strings.TrimSpace(in.Command) == "" {
		return bashInput{}, "", fmt.Errorf("%w: command is required", ErrInvalidCommand)
	}
	if strings.ContainsRune(in.Description, 0) {
		return bashInput{}, "", fmt.Errorf("%w: description must not contain NUL bytes", ErrInvalidCommand)
	}
	if in.Cwd != "" {
		for _, r := range in.Cwd {
			if unicode.IsControl(r) {
				return bashInput{}, "", fmt.Errorf("%w: cwd must not contain control characters", ErrInvalidCommand)
			}
		}
		if strings.TrimSpace(in.Cwd) == "" {
			return bashInput{}, "", fmt.Errorf("%w: cwd must not be whitespace-only", ErrInvalidCommand)
		}
	}
	if in.ForegroundTimeoutMs != nil && *in.ForegroundTimeoutMs <= 0 {
		return bashInput{}, "", fmt.Errorf("%w: foreground_timeout_ms must be >= 1, got %d", ErrInvalidCommand, *in.ForegroundTimeoutMs)
	}
	if in.TimeoutMs != nil && *in.TimeoutMs <= 0 {
		return bashInput{}, "", fmt.Errorf("%w: timeout_ms must be >= 1, got %d", ErrInvalidCommand, *in.TimeoutMs)
	}
	return in, formatBashResolvedTarget(in.Command, in.Daemon), nil
}

// ClassifyCall validates the bash JSON input and returns a compact canonical ResolvedTarget
// ("bash:<cmd>" or "bash:daemon:<cmd>") with SideEffectMutating.
func (t *BashTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	_, resolvedTarget, err := parseBashInput(call.Input)
	if err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	return core.CallMetadata{
		ResolvedTarget: resolvedTarget,
		SideEffect:     core.SideEffectMutating,
	}, nil
}

// Execute invokes CommandExecutor.RunBash and formats either foreground completion
// or auto-backgrounded task output while preserving cancellation semantics.
func (t *BashTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.Result{}, err
	}
	in, resolvedTarget, err := parseBashInput(call.Input)
	if err != nil {
		return errorResult("invalid_arguments", resolvedTarget, fmt.Sprintf("invalid bash arguments: %v", err)), nil
	}
	if t.executor == nil {
		return errorResult(
			"capability_unavailable",
			resolvedTarget,
			fmt.Sprintf("command executor is not configured in this runtime; cannot run %s", resolvedTarget),
		), nil
	}

	req := RunBashRequest{
		SessionID: call.SessionID,
		RunID:     call.RunID,
		ActionID:  call.ActionID,
		Command:   in.Command,
		Cwd:       strings.TrimSpace(in.Cwd),
		Daemon:    in.Daemon,
	}
	if in.ForegroundTimeoutMs != nil {
		req.ForegroundTimeoutMs = *in.ForegroundTimeoutMs
	}
	if in.TimeoutMs != nil {
		req.TimeoutMs = *in.TimeoutMs
	}

	res, err := t.executor.RunBash(ctx, req)
	if err != nil {
		return handleBashError(ctx, resolvedTarget, err)
	}

	return formatBashResult(resolvedTarget, req, res), nil
}

func formatBashResult(resolvedTarget string, req RunBashRequest, res RunBashResult) core.Result {
	daemon := res.Daemon || req.Daemon
	backgrounded := res.Backgrounded || res.Status == TaskStatusRunning
	status := res.Status
	if status == "" {
		switch {
		case backgrounded:
			status = TaskStatusRunning
		case res.ExitCode != nil && *res.ExitCode != 0:
			status = TaskStatusFailed
		default:
			status = TaskStatusExited
		}
	}
	cwd := cmp.Or(res.Cwd, req.Cwd)

	if backgrounded {
		return formatBackgroundedBashResult(resolvedTarget, status, daemon, cwd, res)
	}
	return formatForegroundBashResult(resolvedTarget, status, daemon, cwd, res)
}

func formatBackgroundedBashResult(resolvedTarget string, status TaskStatus, daemon bool, cwd string, res RunBashResult) core.Result {
	meta := map[string]string{
		"target":       resolvedTarget,
		"status":       string(status),
		"backgrounded": "true",
		"daemon":       strconv.FormatBool(daemon),
		"truncated":    strconv.FormatBool(res.Truncated),
	}
	if res.TaskID != "" {
		meta["task_id"] = res.TaskID
	}
	if res.DurationMs > 0 {
		meta["duration_ms"] = strconv.FormatInt(res.DurationMs, 10)
	}
	if cwd != "" {
		meta["cwd"] = cwd
	}
	if res.OutputOffset > 0 || res.NextOffset > 0 {
		meta["output_offset"] = strconv.FormatInt(res.OutputOffset, 10)
	}
	if res.NextOffset > 0 {
		meta["next_offset"] = strconv.FormatInt(res.NextOffset, 10)
	}
	if res.TotalBytes > 0 {
		meta["total_bytes"] = strconv.FormatInt(res.TotalBytes, 10)
	}
	if res.BlobActionID != "" {
		meta["blob_action_id"] = res.BlobActionID
	}

	var b strings.Builder
	fmt.Fprintf(&b, "status: %s\n", status)
	b.WriteString("backgrounded: true\n")
	fmt.Fprintf(&b, "target: %s\n", resolvedTarget)
	if res.TaskID != "" {
		fmt.Fprintf(&b, "task_id: %s\n", res.TaskID)
	}
	fmt.Fprintf(&b, "daemon: %t", daemon)
	if res.DurationMs > 0 {
		fmt.Fprintf(&b, "\nduration_ms: %d", res.DurationMs)
	}
	if cwd != "" {
		fmt.Fprintf(&b, "\ncwd: %s", cwd)
	}
	if res.OutputOffset > 0 || res.NextOffset > 0 {
		fmt.Fprintf(&b, "\noutput_offset: %d", res.OutputOffset)
	}
	if res.NextOffset > 0 {
		fmt.Fprintf(&b, "\nnext_offset: %d", res.NextOffset)
	}
	if res.TotalBytes > 0 {
		fmt.Fprintf(&b, "\ntotal_bytes: %d", res.TotalBytes)
	}
	if res.Truncated {
		b.WriteString("\ntruncated: true")
	}
	if res.BlobActionID != "" {
		fmt.Fprintf(&b, "\nblob_action_id: %s", res.BlobActionID)
	}
	if res.TaskID != "" {
		fmt.Fprintf(&b, "\nhint: Command exceeded foreground wait and is still running in the background. Use the task tool with task_id=%q to check status (action=\"status\"), read incremental output (action=\"output\", offset=%d), send stdin (action=\"input\"), or stop it (action=\"stop\").", res.TaskID, res.NextOffset)
	} else {
		b.WriteString("\nhint: Command exceeded foreground wait and is still running in the background. Use the task tool (action=\"list\") to locate it, inspect incremental output, send stdin, or stop it.")
	}
	if res.Output != "" {
		b.WriteString("\n---\n")
		b.WriteString(res.Output)
	}

	return core.Result{
		Output:   b.String(),
		Metadata: meta,
	}
}

func formatForegroundBashResult(resolvedTarget string, status TaskStatus, daemon bool, cwd string, res RunBashResult) core.Result {
	isError, errCode := classifyForegroundOutcome(status, res.ExitCode)

	meta := map[string]string{
		"target":       resolvedTarget,
		"status":       string(status),
		"backgrounded": "false",
		"daemon":       strconv.FormatBool(daemon),
		"duration_ms":  strconv.FormatInt(res.DurationMs, 10),
		"truncated":    strconv.FormatBool(res.Truncated),
	}
	if res.TaskID != "" {
		meta["task_id"] = res.TaskID
	}
	if res.ExitCode != nil {
		meta["exit_code"] = strconv.Itoa(*res.ExitCode)
	}
	if cwd != "" {
		meta["cwd"] = cwd
	}
	if res.OutputOffset > 0 || res.NextOffset > 0 {
		meta["output_offset"] = strconv.FormatInt(res.OutputOffset, 10)
	}
	if res.NextOffset > 0 {
		meta["next_offset"] = strconv.FormatInt(res.NextOffset, 10)
	}
	if res.TotalBytes > 0 {
		meta["total_bytes"] = strconv.FormatInt(res.TotalBytes, 10)
	}
	if res.BlobActionID != "" {
		meta["blob_action_id"] = res.BlobActionID
	}
	if errCode != "" {
		meta["error_code"] = errCode
	}

	var b strings.Builder
	fmt.Fprintf(&b, "status: %s\n", status)
	fmt.Fprintf(&b, "target: %s", resolvedTarget)
	if res.TaskID != "" {
		fmt.Fprintf(&b, "\ntask_id: %s", res.TaskID)
	}
	if res.ExitCode != nil {
		fmt.Fprintf(&b, "\nexit_code: %d", *res.ExitCode)
	}
	fmt.Fprintf(&b, "\nduration_ms: %d", res.DurationMs)
	if cwd != "" {
		fmt.Fprintf(&b, "\ncwd: %s", cwd)
	}
	if daemon {
		b.WriteString("\ndaemon: true")
	}
	if res.OutputOffset > 0 || res.NextOffset > 0 {
		fmt.Fprintf(&b, "\noutput_offset: %d", res.OutputOffset)
	}
	if res.NextOffset > 0 {
		fmt.Fprintf(&b, "\nnext_offset: %d", res.NextOffset)
	}
	if res.TotalBytes > 0 {
		fmt.Fprintf(&b, "\ntotal_bytes: %d", res.TotalBytes)
	}
	if res.Truncated {
		b.WriteString("\ntruncated: true")
	}
	if res.BlobActionID != "" {
		fmt.Fprintf(&b, "\nblob_action_id: %s", res.BlobActionID)
	}
	switch {
	case res.Truncated && res.BlobActionID != "":
		fmt.Fprintf(&b, "\nhint: Output was truncated. Use read with path=\"blob://%s\" to inspect the full output.", res.BlobActionID)
	case res.Truncated && res.TotalBytes > 0 && res.NextOffset >= res.TotalBytes:
		if res.OutputOffset > 0 {
			fmt.Fprintf(&b, "\nhint: Earlier output (bytes 0-%d) was evicted from the ring buffer; showing the retained tail through EOF.", res.OutputOffset)
		} else {
			b.WriteString("\nhint: Earlier output was truncated/evicted from the output buffer; output has reached EOF.")
		}
	case res.Truncated && res.TaskID != "" && res.NextOffset > 0:
		fmt.Fprintf(&b, "\nhint: Output was truncated. Use the task tool with action=\"output\", task_id=%q, offset=%d to read remaining output.", res.TaskID, res.NextOffset)
	}
	if res.Output != "" {
		b.WriteString("\n---\n")
		b.WriteString(res.Output)
	} else {
		b.WriteString("\noutput: (empty)")
	}

	return core.Result{
		Output:   b.String(),
		IsError:  isError,
		Metadata: meta,
	}
}

func classifyForegroundOutcome(status TaskStatus, exitCode *int) (isError bool, errorCode string) {
	switch {
	case status == TaskStatusTimedOut:
		return true, "timed_out"
	case status == TaskStatusStopped:
		return true, "stopped"
	case exitCode != nil && *exitCode != 0:
		return true, "non_zero_exit"
	case status == TaskStatusFailed:
		return true, "command_failed"
	default:
		return false, ""
	}
}

func handleBashError(ctx context.Context, resolvedTarget string, err error) (core.Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return core.Result{}, ctxErr
	}
	switch {
	case errors.Is(err, ErrCapabilityUnavailable):
		return errorResult("capability_unavailable", resolvedTarget, fmt.Sprintf("command executor is unavailable for %s: %v", resolvedTarget, err)), nil
	case errors.Is(err, ErrDedicatedWorkspaceMissing):
		return errorResult("dedicated_workspace_missing", resolvedTarget, fmt.Sprintf("dedicated session workspace is missing and cannot run %s without falling back: %v", resolvedTarget, err)), nil
	case errors.Is(err, ErrWorkspaceMissing):
		return errorResult("workspace_missing", resolvedTarget, fmt.Sprintf("session workspace directory is missing and cannot run %s: %v", resolvedTarget, err)), nil
	case errors.Is(err, ErrInvalidCommand):
		return errorResult("invalid_arguments", resolvedTarget, fmt.Sprintf("invalid bash arguments: %v", err)), nil
	default:
		return errorResult("bash_failed", resolvedTarget, fmt.Sprintf("failed to execute %s: %v", resolvedTarget, err)), nil
	}
}

func formatBashResolvedTarget(command string, daemon bool) string {
	compact := compactCommandPreview(command, maxBashTargetCommandBytes)
	if daemon {
		return TargetPrefixBashDaemon + compact
	}
	return TargetPrefixBash + compact
}

func compactCommandPreview(command string, maxBytes int) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, command)
	normalized := strings.Join(strings.Fields(cleaned), " ")
	return truncateUTF8WithEllipsis(normalized, maxBytes)
}

func truncateUTF8WithEllipsis(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxBytes - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	prefix := strings.TrimRight(s[:cut], " ")
	if prefix == "" {
		prefix = s[:cut]
	}
	return prefix + "..."
}

func decodeStrictJSONObject(raw json.RawMessage, dst any, sentinel error) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: input JSON object is required", sentinel)
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("%w: input must be a JSON object", sentinel)
	}
	if !utf8.Valid(trimmed) {
		return fmt.Errorf("%w: input must be valid UTF-8", sentinel)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid input JSON: %w", sentinel, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: input must contain a single JSON object", sentinel)
	}
	return nil
}
