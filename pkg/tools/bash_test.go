package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/tools"
)

type stubCommandExecutor struct {
	fn func(ctx context.Context, req tools.RunBashRequest) (tools.RunBashResult, error)
}

func (s stubCommandExecutor) RunBash(ctx context.Context, req tools.RunBashRequest) (tools.RunBashResult, error) {
	return s.fn(ctx, req)
}

func intPtr(v int) *int { return &v }

func TestBashTool_DefinitionSchemaAndClassifyCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bt := tools.NewBashTool(nil)

	def, err := core.DefinitionOf(bt)
	if err != nil {
		t.Fatalf("DefinitionOf(BashTool) err = %v", err)
	}
	if def.Name != tools.ToolNameBash || def.SideEffect != core.SideEffectMutating || def.Description == "" {
		t.Fatalf("unexpected BashTool definition: %+v", def)
	}

	schema1 := bt.Schema()
	schema1[0] = 'X'
	if bytes.Equal(bt.Schema(), schema1) {
		t.Fatal("Schema() did not return an independent clone")
	}

	var parsedSchema struct {
		Type                 string         `json:"type"`
		Properties           map[string]any `json:"properties"`
		Required             []string       `json:"required"`
		AdditionalProperties *bool          `json:"additionalProperties"`
	}
	if err := json.Unmarshal(bt.Schema(), &parsedSchema); err != nil {
		t.Fatalf("unmarshal bash schema: %v", err)
	}
	if parsedSchema.Type != "object" || parsedSchema.AdditionalProperties == nil || *parsedSchema.AdditionalProperties {
		t.Fatalf("unexpected bash schema envelope: %+v", parsedSchema)
	}
	if !slices.Equal(parsedSchema.Required, []string{"command"}) {
		t.Fatalf("bash schema required = %v, want [command]", parsedSchema.Required)
	}
	for _, field := range []string{"command", "description", "cwd", "foreground_timeout_ms", "timeout_ms", "daemon"} {
		if _, ok := parsedSchema.Properties[field]; !ok {
			t.Errorf("bash schema missing property %q", field)
		}
	}

	validCases := []struct {
		name       string
		input      string
		wantTarget string
	}{
		{
			name:       "simple_command",
			input:      `{"command":"go test ./pkg/tools/..."}`,
			wantTarget: "bash:go test ./pkg/tools/...",
		},
		{
			name:       "with_optional_description",
			input:      `{"command":"go test ./pkg/tools/...","description":"Run Go tools unit tests"}`,
			wantTarget: "bash:go test ./pkg/tools/...",
		},
		{
			name:       "multiline_and_whitespace_compacted",
			input:      `{"command":"  set -e\n\tgo   test   ./...  ","cwd":"sub/dir","foreground_timeout_ms":5000,"timeout_ms":60000}`,
			wantTarget: "bash:set -e go test ./...",
		},
		{
			name:       "daemon_prefix",
			input:      `{"command":"npm run dev -- --port 5173","daemon":true}`,
			wantTarget: "bash:daemon:npm run dev -- --port 5173",
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			meta, err := core.ResolveCallMetadata(ctx, bt, core.Call{
				ToolName: tools.ToolNameBash,
				Input:    json.RawMessage(tc.input),
			})
			if err != nil {
				t.Fatalf("ResolveCallMetadata(%s) err = %v", tc.input, err)
			}
			if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != core.SideEffectMutating {
				t.Fatalf("meta = %+v, want target=%q side_effect=mutating", meta, tc.wantTarget)
			}
		})
	}

	// Long multibyte UTF-8 commands truncate cleanly on rune boundaries.
	longCmd := "echo " + strings.Repeat("中文命令输出", 20)
	longIn, _ := json.Marshal(map[string]any{"command": longCmd})
	longMeta, err := core.ResolveCallMetadata(ctx, bt, core.Call{ToolName: tools.ToolNameBash, Input: longIn})
	if err != nil {
		t.Fatalf("ResolveCallMetadata(long UTF-8) err = %v", err)
	}
	if !strings.HasPrefix(longMeta.ResolvedTarget, tools.TargetPrefixBash) || !strings.HasSuffix(longMeta.ResolvedTarget, "...") {
		t.Fatalf("long ResolvedTarget = %q, want bash:... prefix and ellipsis", longMeta.ResolvedTarget)
	}
	if !utf8.ValidString(longMeta.ResolvedTarget) {
		t.Fatalf("long ResolvedTarget is not valid UTF-8: %q", longMeta.ResolvedTarget)
	}
	if preview := strings.TrimPrefix(longMeta.ResolvedTarget, tools.TargetPrefixBash); len(preview) > 96 {
		t.Fatalf("command preview len = %d, want <= 96 (%q)", len(preview), preview)
	}

	// Invalid arguments fail closed with ErrInvalidCommand and SideEffectUnknown.
	invalidCases := []struct {
		name  string
		input []byte
	}{
		{"empty_body", []byte(``)},
		{"non_object", []byte(`["ls"]`)},
		{"malformed_json", []byte(`{"command":`)},
		{"invalid_utf8", []byte("{\"command\":\"\xff\"}")},
		{"trailing_json", []byte(`{"command":"ls"}{"extra":1}`)},
		{"missing_command", []byte(`{}`)},
		{"whitespace_command", []byte(`{"command":"   \n\t  "}`)},
		{"nul_in_command", []byte(`{"command":"echo \u0000hi"}`)},
		{"nul_in_description", []byte(`{"command":"ls","description":"list\u0000files"}`)},
		{"non_string_description", []byte(`{"command":"ls","description":123}`)},
		{"whitespace_cwd", []byte(`{"command":"ls","cwd":"   "}`)},
		{"control_char_cwd", []byte(`{"command":"ls","cwd":"dir\nnext"}`)},
		{"zero_foreground_timeout", []byte(`{"command":"ls","foreground_timeout_ms":0}`)},
		{"negative_foreground_timeout", []byte(`{"command":"ls","foreground_timeout_ms":-1}`)},
		{"zero_timeout", []byte(`{"command":"ls","timeout_ms":0}`)},
		{"negative_timeout", []byte(`{"command":"ls","timeout_ms":-50}`)},
		{"unknown_field_timeoutMs", []byte(`{"command":"ls","timeoutMs":1000}`)},
		{"unknown_field_shell", []byte(`{"command":"ls","shell":"/bin/bash"}`)},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			meta, err := core.ResolveCallMetadata(ctx, bt, core.Call{
				ToolName: tools.ToolNameBash,
				Input:    tc.input,
			})
			if !errors.Is(err, tools.ErrInvalidCommand) {
				t.Fatalf("ResolveCallMetadata(%s) err = %v, want ErrInvalidCommand", tc.name, err)
			}
			if meta.SideEffect != core.SideEffectUnknown {
				t.Fatalf("failed ClassifyCall side_effect = %q, want unknown", meta.SideEffect)
			}
		})
	}

	// Nil context is normalized safely; canceled context propagates context.Canceled.
	var nilCtx context.Context
	if meta, err := bt.ClassifyCall(nilCtx, core.Call{Input: json.RawMessage(`{"command":"pwd"}`)}); err != nil || meta.ResolvedTarget != "bash:pwd" {
		t.Fatalf("ClassifyCall(nilCtx) = (%+v, %v), want bash:pwd", meta, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := bt.ClassifyCall(canceledCtx, core.Call{Input: json.RawMessage(`{"command":"pwd"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClassifyCall(canceled) err = %v, want context.Canceled", err)
	}
}

func TestBashTool_ExecuteForegroundOutcomes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var captured tools.RunBashRequest
	bt := tools.NewBashTool(stubCommandExecutor{fn: func(_ context.Context, req tools.RunBashRequest) (tools.RunBashResult, error) {
		captured = req
		switch req.Command {
		case "go test ./pkg/tools":
			return tools.RunBashResult{
				TaskID:     "tsk_ok_1",
				Status:     tools.TaskStatusExited,
				ExitCode:   intPtr(0),
				Output:     "ok  github.com/wax0629/eri/pkg/tools 0.12s\n",
				DurationMs: 120,
				Cwd:        "/workspace/repo",
			}, nil
		case "true":
			return tools.RunBashResult{
				ExitCode:   intPtr(0),
				DurationMs: 5,
				Cwd:        "/workspace/repo",
			}, nil
		case "go test ./failing":
			return tools.RunBashResult{
				TaskID:     "tsk_fail_1",
				Status:     tools.TaskStatusFailed,
				ExitCode:   intPtr(1),
				Output:     "--- FAIL: TestBroken (0.01s)\n    broken_test.go:12: got 1, want 2\nFAIL\n",
				DurationMs: 430,
				Cwd:        "/workspace/repo",
			}, nil
		case "exit 2":
			return tools.RunBashResult{
				ExitCode:   intPtr(2),
				Output:     "stderr: invalid flag\n",
				DurationMs: 11,
			}, nil
		case "sleep 99":
			return tools.RunBashResult{
				TaskID:     "tsk_to_1",
				Status:     tools.TaskStatusTimedOut,
				Output:     "partial output before timeout\n",
				DurationMs: 5000,
				Cwd:        "/workspace/repo",
			}, nil
		case "stopped cmd":
			return tools.RunBashResult{
				TaskID:     "tsk_stop_1",
				Status:     tools.TaskStatusStopped,
				Output:     "interrupted\n",
				DurationMs: 300,
			}, nil
		case "signal fail":
			return tools.RunBashResult{
				TaskID:     "tsk_sig_1",
				Status:     tools.TaskStatusFailed,
				Output:     "killed by signal\n",
				DurationMs: 25,
				Daemon:     req.Daemon,
			}, nil
		case "big blob":
			return tools.RunBashResult{
				TaskID:       "tsk_blob_1",
				Status:       tools.TaskStatusExited,
				ExitCode:     intPtr(0),
				Output:       "head of huge output...\n",
				OutputOffset: 0,
				NextOffset:   23,
				Truncated:    true,
				DurationMs:   90,
				BlobActionID: "act_big_1",
			}, nil
		case "big task":
			return tools.RunBashResult{
				TaskID:       "tsk_trunc_1",
				Status:       tools.TaskStatusExited,
				ExitCode:     intPtr(0),
				Output:       "chunk 1\n",
				OutputOffset: 0,
				NextOffset:   8,
				TotalBytes:   64,
				Truncated:    true,
				DurationMs:   40,
			}, nil
		case "big task unknown total":
			return tools.RunBashResult{
				TaskID:       "tsk_trunc_legacy",
				Status:       tools.TaskStatusExited,
				ExitCode:     intPtr(0),
				Output:       "chunk 1\n",
				OutputOffset: 0,
				NextOffset:   8,
				Truncated:    true,
				DurationMs:   35,
			}, nil
		case "evicted eof":
			return tools.RunBashResult{
				TaskID:       "tsk_evicted",
				Status:       tools.TaskStatusExited,
				ExitCode:     intPtr(0),
				Output:       "tail output\n",
				OutputOffset: 65536,
				NextOffset:   70000,
				TotalBytes:   70000,
				Truncated:    true,
				DurationMs:   125,
			}, nil
		case "evicted eof zero offset":
			return tools.RunBashResult{
				TaskID:     "tsk_evicted_zero",
				Status:     tools.TaskStatusExited,
				ExitCode:   intPtr(0),
				Output:     "tail only\n",
				NextOffset: 70000,
				TotalBytes: 70000,
				Truncated:  true,
				DurationMs: 120,
			}, nil
		default:
			return tools.RunBashResult{}, errors.New("unexpected command")
		}
	}})

	// 1) Synchronous exit 0 forwards full request context and formats structured output + metadata.
	okRes, err := bt.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameBash,
		SessionID: "sess_1",
		RunID:     "run_1",
		ActionID:  "act_1",
		Input:     json.RawMessage(`{"command":"go test ./pkg/tools","cwd":" ./sub ","foreground_timeout_ms":15000,"timeout_ms":60000}`),
	})
	if err != nil || okRes.IsError {
		t.Fatalf("sync success = (%+v, %v), want non-error", okRes, err)
	}
	if captured.SessionID != "sess_1" || captured.RunID != "run_1" || captured.ActionID != "act_1" ||
		captured.Command != "go test ./pkg/tools" || captured.Cwd != "./sub" ||
		captured.ForegroundTimeoutMs != 15000 || captured.TimeoutMs != 60000 || captured.Daemon {
		t.Fatalf("captured RunBashRequest = %+v", captured)
	}
	if okRes.Metadata["status"] != "exited" || okRes.Metadata["exit_code"] != "0" || okRes.Metadata["duration_ms"] != "120" || okRes.Metadata["cwd"] != "/workspace/repo" || okRes.Metadata["backgrounded"] != "false" {
		t.Fatalf("unexpected sync metadata: %+v", okRes.Metadata)
	}
	for _, want := range []string{"status: exited", "exit_code: 0", "duration_ms: 120", "cwd: /workspace/repo", "ok  github.com/wax0629/eri/pkg/tools"} {
		if !strings.Contains(okRes.Output, want) {
			t.Errorf("sync output missing %q:\n%s", want, okRes.Output)
		}
	}

	// 2) Empty output with inferred exited status.
	emptyRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"true"}`)})
	if err != nil || emptyRes.IsError || emptyRes.Metadata["status"] != "exited" || !strings.Contains(emptyRes.Output, "output: (empty)") {
		t.Fatalf("empty output = (%+v, %v)", emptyRes, err)
	}

	// 3) Non-zero exit preserves full stderr/stdout, exit_code, cwd, and duration_ms for model self-repair.
	failRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"go test ./failing"}`)})
	if err != nil {
		t.Fatalf("non-zero exit returned fatal Go error: %v", err)
	}
	if !failRes.IsError || failRes.Metadata["status"] != "failed" || failRes.Metadata["exit_code"] != "1" || failRes.Metadata["error_code"] != "non_zero_exit" {
		t.Fatalf("non-zero exit result = %+v", failRes)
	}
	for _, want := range []string{"status: failed", "exit_code: 1", "duration_ms: 430", "cwd: /workspace/repo", "FAIL: TestBroken", "got 1, want 2"} {
		if !strings.Contains(failRes.Output, want) {
			t.Errorf("non-zero output missing %q:\n%s", want, failRes.Output)
		}
	}

	// 4) Non-zero exit with empty Status infers failed.
	inferredFail, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"exit 2"}`)})
	if err != nil || !inferredFail.IsError || inferredFail.Metadata["status"] != "failed" || inferredFail.Metadata["exit_code"] != "2" || !strings.Contains(inferredFail.Output, "stderr: invalid flag") {
		t.Fatalf("inferred non-zero fail = (%+v, %v)", inferredFail, err)
	}

	// 5) Timed-out and stopped foreground outcomes preserve partial output and distinct error codes.
	toRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"sleep 99"}`)})
	if err != nil || !toRes.IsError || toRes.Metadata["status"] != "timed_out" || toRes.Metadata["error_code"] != "timed_out" || !strings.Contains(toRes.Output, "partial output before timeout") {
		t.Fatalf("timed_out result = (%+v, %v)", toRes, err)
	}
	stopRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"stopped cmd"}`)})
	if err != nil || !stopRes.IsError || stopRes.Metadata["status"] != "stopped" || stopRes.Metadata["error_code"] != "stopped" || !strings.Contains(stopRes.Output, "interrupted") {
		t.Fatalf("stopped result = (%+v, %v)", stopRes, err)
	}
	sigRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"signal fail","daemon":true}`)})
	if err != nil || !sigRes.IsError || sigRes.Metadata["status"] != "failed" || sigRes.Metadata["error_code"] != "command_failed" || sigRes.Metadata["daemon"] != "true" || !strings.Contains(sigRes.Output, "daemon: true") {
		t.Fatalf("failed daemon startup result = (%+v, %v)", sigRes, err)
	}

	// 6) Truncated outputs emit actionable blob:// or task continuation hints.
	blobRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"big blob"}`)})
	if err != nil || blobRes.IsError || blobRes.Metadata["blob_action_id"] != "act_big_1" || blobRes.Metadata["truncated"] != "true" || !strings.Contains(blobRes.Output, `blob://act_big_1`) {
		t.Fatalf("truncated blob result = (%+v, %v)", blobRes, err)
	}
	truncTaskRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"big task"}`)})
	if err != nil || truncTaskRes.IsError || truncTaskRes.Metadata["next_offset"] != "8" || truncTaskRes.Metadata["total_bytes"] != "64" || !strings.Contains(truncTaskRes.Output, `task_id="tsk_trunc_1", offset=8`) || !strings.Contains(truncTaskRes.Output, "total_bytes: 64") {
		t.Fatalf("truncated task result = (%+v, %v)", truncTaskRes, err)
	}
	legacyTruncRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"big task unknown total"}`)})
	if err != nil || legacyTruncRes.IsError || !strings.Contains(legacyTruncRes.Output, `task_id="tsk_trunc_legacy", offset=8`) {
		t.Fatalf("legacy truncated task result = (%+v, %v)", legacyTruncRes, err)
	}
	evictedEOFRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"evicted eof"}`)})
	if err != nil || evictedEOFRes.IsError {
		t.Fatalf("evicted EOF result = (%+v, %v)", evictedEOFRes, err)
	}
	if evictedEOFRes.Metadata["truncated"] != "true" || evictedEOFRes.Metadata["output_offset"] != "65536" || evictedEOFRes.Metadata["next_offset"] != "70000" || evictedEOFRes.Metadata["total_bytes"] != "70000" {
		t.Fatalf("evicted EOF metadata = %+v", evictedEOFRes.Metadata)
	}
	if !strings.Contains(evictedEOFRes.Output, "evicted from the ring buffer") || strings.Contains(evictedEOFRes.Output, "offset=70000") || strings.Contains(evictedEOFRes.Output, `action="output"`) {
		t.Fatalf("evicted EOF output unexpectedly prompted continuation:\n%s", evictedEOFRes.Output)
	}
	evictedZeroRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"evicted eof zero offset"}`)})
	if err != nil || evictedZeroRes.IsError || !strings.Contains(evictedZeroRes.Output, "reached EOF") || strings.Contains(evictedZeroRes.Output, "offset=70000") {
		t.Fatalf("evicted zero-offset EOF result = (%+v, %v)", evictedZeroRes, err)
	}
}

func TestBashTool_ExecuteBackgroundedAndDaemon(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var captured tools.RunBashRequest
	bt := tools.NewBashTool(stubCommandExecutor{fn: func(_ context.Context, req tools.RunBashRequest) (tools.RunBashResult, error) {
		captured = req
		switch {
		case req.Daemon:
			return tools.RunBashResult{
				TaskID:       "tsk_dev_1",
				Status:       tools.TaskStatusRunning,
				Output:       "VITE ready in 210 ms\nLocal: http://127.0.0.1:5173/\n",
				OutputOffset: 0,
				NextOffset:   50,
				DurationMs:   1000,
				Cwd:          "/workspace/web",
				Backgrounded: true,
				Daemon:       true,
			}, nil
		case req.Command == "no-id-bg":
			return tools.RunBashResult{
				Backgrounded: true,
				DurationMs:   500,
			}, nil
		default:
			return tools.RunBashResult{
				TaskID:       "tsk_build_1",
				Status:       tools.TaskStatusRunning,
				Output:       "building packages...\n",
				OutputOffset: 0,
				NextOffset:   21,
				TotalBytes:   128,
				Truncated:    true,
				DurationMs:   15000,
				Cwd:          "/workspace/repo",
				Backgrounded: true,
			}, nil
		}
	}})

	// Auto-backgrounded long command (non-daemon).
	bgRes, err := bt.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameBash,
		SessionID: "sess_bg",
		RunID:     "run_bg",
		ActionID:  "act_bg",
		Input:     json.RawMessage(`{"command":"go test -race ./...","foreground_timeout_ms":15000}`),
	})
	if err != nil || bgRes.IsError {
		t.Fatalf("backgrounded result = (%+v, %v), want non-error", bgRes, err)
	}
	if bgRes.Metadata["status"] != "running" || bgRes.Metadata["backgrounded"] != "true" || bgRes.Metadata["task_id"] != "tsk_build_1" || bgRes.Metadata["daemon"] != "false" || bgRes.Metadata["next_offset"] != "21" || bgRes.Metadata["total_bytes"] != "128" {
		t.Fatalf("unexpected backgrounded metadata: %+v", bgRes.Metadata)
	}
	for _, want := range []string{
		"status: running",
		"backgrounded: true",
		"task_id: tsk_build_1",
		"daemon: false",
		`task_id="tsk_build_1"`,
		"offset=21",
		"building packages...",
	} {
		if !strings.Contains(bgRes.Output, want) {
			t.Errorf("backgrounded output missing %q:\n%s", want, bgRes.Output)
		}
	}

	// Daemon preview server mode.
	daemonRes, err := bt.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameBash,
		SessionID: "sess_bg",
		RunID:     "run_bg",
		Input:     json.RawMessage(`{"command":"npm run dev","cwd":"web","foreground_timeout_ms":1000,"daemon":true}`),
	})
	if err != nil || daemonRes.IsError {
		t.Fatalf("daemon result = (%+v, %v), want non-error", daemonRes, err)
	}
	if !captured.Daemon || captured.ForegroundTimeoutMs != 1000 || captured.TimeoutMs != 0 {
		t.Fatalf("daemon request = %+v, want Daemon=true ForegroundTimeoutMs=1000 TimeoutMs=0", captured)
	}
	if daemonRes.Metadata["target"] != "bash:daemon:npm run dev" || daemonRes.Metadata["daemon"] != "true" || daemonRes.Metadata["task_id"] != "tsk_dev_1" || daemonRes.Metadata["backgrounded"] != "true" {
		t.Fatalf("unexpected daemon metadata: %+v", daemonRes.Metadata)
	}
	for _, want := range []string{"status: running", "backgrounded: true", "task_id: tsk_dev_1", "daemon: true", "VITE ready"} {
		if !strings.Contains(daemonRes.Output, want) {
			t.Errorf("daemon output missing %q:\n%s", want, daemonRes.Output)
		}
	}

	// Backgrounded without TaskID falls back cleanly to action="list" guidance.
	noIDRes, err := bt.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"no-id-bg"}`)})
	if err != nil || noIDRes.IsError || noIDRes.Metadata["status"] != "running" || !strings.Contains(noIDRes.Output, `action="list"`) {
		t.Fatalf("backgrounded without task_id = (%+v, %v)", noIDRes, err)
	}
}

func TestBashTool_ValidationErrorsNilExecutorAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil executor returns capability_unavailable cleanly without panicking.
	unwired := tools.NewBashTool(nil)
	res, err := unwired.Execute(ctx, core.Call{ToolName: tools.ToolNameBash, Input: json.RawMessage(`{"command":"echo hi"}`)})
	if err != nil || !res.IsError || res.Metadata["error_code"] != "capability_unavailable" {
		t.Fatalf("unwired bash = (%+v, %v), want capability_unavailable", res, err)
	}

	// Invalid arguments never invoke executor.
	calls := 0
	guarded := tools.NewBashTool(stubCommandExecutor{fn: func(_ context.Context, _ tools.RunBashRequest) (tools.RunBashResult, error) {
		calls++
		return tools.RunBashResult{}, nil
	}})
	for _, raw := range []string{
		`{}`,
		`{"command":"   "}`,
		`{"command":"ls","foreground_timeout_ms":0}`,
		`{"command":"ls","timeout_ms":-10}`,
		`{"command":"ls","unknownField":true}`,
		`{"command":"ls"}{"extra":1}`,
	} {
		r, err := guarded.Execute(ctx, core.Call{ToolName: tools.ToolNameBash, Input: json.RawMessage(raw)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != "invalid_arguments" {
			t.Fatalf("Execute(%s) = (%+v, %v), want invalid_arguments", raw, r, err)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid arguments invoked executor %d times, want 0", calls)
	}

	// Backend error mappings (including Invariant #3 dedicated_workspace_missing and internal sub-timeout).
	errBT := tools.NewBashTool(stubCommandExecutor{fn: func(_ context.Context, req tools.RunBashRequest) (tools.RunBashResult, error) {
		switch req.Command {
		case "dedicated":
			return tools.RunBashResult{}, fmt.Errorf("%w: /tmp/deleted-wt", tools.ErrDedicatedWorkspaceMissing)
		case "missing":
			return tools.RunBashResult{}, tools.ErrWorkspaceMissing
		case "unavail":
			return tools.RunBashResult{}, fmt.Errorf("%w: shell disabled", tools.ErrCapabilityUnavailable)
		case "badcmd":
			return tools.RunBashResult{}, fmt.Errorf("%w: cwd does not exist", tools.ErrInvalidCommand)
		case "subtimeout":
			return tools.RunBashResult{}, fmt.Errorf("helper wait: %w", context.DeadlineExceeded)
		default:
			return tools.RunBashResult{}, errors.New("exec failed: permission denied")
		}
	}})
	for _, tc := range []struct {
		cmd      string
		wantCode string
	}{
		{"dedicated", "dedicated_workspace_missing"},
		{"missing", "workspace_missing"},
		{"unavail", "capability_unavailable"},
		{"badcmd", "invalid_arguments"},
		{"subtimeout", "bash_failed"},
		{"perm", "bash_failed"},
	} {
		r, err := errBT.Execute(ctx, core.Call{Input: json.RawMessage(`{"command":"` + tc.cmd + `"}`)})
		if err != nil {
			t.Fatalf("cmd %s returned fatal err %v, want tool error result", tc.cmd, err)
		}
		if !r.IsError || r.Metadata["error_code"] != tc.wantCode {
			t.Fatalf("cmd %s result = %+v, want error_code=%q", tc.cmd, r, tc.wantCode)
		}
	}

	// Pre-canceled and mid-execution canceled contexts propagate context.Canceled as Go error.
	preCanceled, cancelPre := context.WithCancel(ctx)
	cancelPre()
	if _, err := errBT.Execute(preCanceled, core.Call{Input: json.RawMessage(`{"command":"echo hi"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Execute err = %v, want context.Canceled", err)
	}

	execCtx, cancelExec := context.WithCancel(ctx)
	cancelBT := tools.NewBashTool(stubCommandExecutor{fn: func(c context.Context, _ tools.RunBashRequest) (tools.RunBashResult, error) {
		cancelExec()
		return tools.RunBashResult{}, c.Err()
	}})
	if _, err := cancelBT.Execute(execCtx, core.Call{Input: json.RawMessage(`{"command":"sleep 10"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-execution canceled Execute err = %v, want context.Canceled", err)
	}
}
