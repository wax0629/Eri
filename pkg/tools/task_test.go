package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/tools"
)

type stubTaskManager struct {
	listFn   func(ctx context.Context, req tools.ListTasksRequest) (tools.ListTasksResult, error)
	getFn    func(ctx context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error)
	outputFn func(ctx context.Context, req tools.ReadTaskOutputRequest) (tools.ReadTaskOutputResult, error)
	inputFn  func(ctx context.Context, req tools.WriteTaskInputRequest) (tools.WriteTaskInputResult, error)
	stopFn   func(ctx context.Context, req tools.StopTaskRequest) (tools.TaskInfo, error)
}

func (s stubTaskManager) ListTasks(ctx context.Context, req tools.ListTasksRequest) (tools.ListTasksResult, error) {
	return s.listFn(ctx, req)
}

func (s stubTaskManager) GetTask(ctx context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
	return s.getFn(ctx, req)
}

func (s stubTaskManager) ReadTaskOutput(ctx context.Context, req tools.ReadTaskOutputRequest) (tools.ReadTaskOutputResult, error) {
	return s.outputFn(ctx, req)
}

func (s stubTaskManager) WriteTaskInput(ctx context.Context, req tools.WriteTaskInputRequest) (tools.WriteTaskInputResult, error) {
	return s.inputFn(ctx, req)
}

func (s stubTaskManager) StopTask(ctx context.Context, req tools.StopTaskRequest) (tools.TaskInfo, error) {
	return s.stopFn(ctx, req)
}

func TestTaskTool_DefinitionSchemaEnumsAndClassifyCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tt := tools.NewTaskTool(nil)

	def, err := core.DefinitionOf(tt)
	if err != nil {
		t.Fatalf("DefinitionOf(TaskTool) err = %v", err)
	}
	if def.Name != tools.ToolNameTask || def.SideEffect != core.SideEffectUnknown || def.Description == "" {
		t.Fatalf("unexpected TaskTool definition: %+v", def)
	}

	schema1 := tt.Schema()
	schema1[0] = 'X'
	if bytes.Equal(tt.Schema(), schema1) {
		t.Fatal("Schema() did not return an independent clone")
	}

	var parsedSchema struct {
		Type       string `json:"type"`
		Properties map[string]struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required             []string `json:"required"`
		AdditionalProperties *bool    `json:"additionalProperties"`
	}
	if err := json.Unmarshal(tt.Schema(), &parsedSchema); err != nil {
		t.Fatalf("unmarshal task schema: %v", err)
	}
	if parsedSchema.Type != "object" || parsedSchema.AdditionalProperties == nil || *parsedSchema.AdditionalProperties {
		t.Fatalf("unexpected task schema envelope: %+v", parsedSchema)
	}
	if !slices.Equal(parsedSchema.Required, []string{"action"}) {
		t.Fatalf("task schema required = %v, want [action]", parsedSchema.Required)
	}
	for _, field := range []string{"action", "task_id", "offset", "limit_bytes", "data", "append_newline", "include_finished"} {
		if _, ok := parsedSchema.Properties[field]; !ok {
			t.Errorf("task schema missing property %q", field)
		}
	}
	wantActions := []string{"list", "status", "output", "input", "stop", "wait"}
	if !slices.Equal(parsedSchema.Properties["action"].Enum, wantActions) {
		t.Fatalf("task schema action.enum = %v, want %v", parsedSchema.Properties["action"].Enum, wantActions)
	}

	// Enum helpers.
	for _, s := range []tools.TaskStatus{tools.TaskStatusRunning, tools.TaskStatusExited, tools.TaskStatusFailed, tools.TaskStatusStopped, tools.TaskStatusTimedOut} {
		if !s.IsValid() {
			t.Errorf("TaskStatus(%q).IsValid() = false", s)
		}
		if s.IsTerminal() != (s != tools.TaskStatusRunning) {
			t.Errorf("TaskStatus(%q).IsTerminal() = %v", s, s.IsTerminal())
		}
	}
	if tools.TaskStatus("bogus").IsValid() || tools.TaskStatus("bogus").IsTerminal() {
		t.Fatal("invalid TaskStatus reported valid or terminal")
	}
	for _, a := range []tools.TaskAction{tools.TaskActionList, tools.TaskActionStatus, tools.TaskActionOutput, tools.TaskActionWait} {
		if !a.IsValid() || !a.IsReadOnly() {
			t.Errorf("TaskAction(%q) expected valid & read-only", a)
		}
	}
	for _, a := range []tools.TaskAction{tools.TaskActionInput, tools.TaskActionStop} {
		if !a.IsValid() || a.IsReadOnly() {
			t.Errorf("TaskAction(%q) expected valid & mutating", a)
		}
	}
	if tools.TaskAction("kill").IsValid() || tools.TaskAction("kill").IsReadOnly() {
		t.Fatal("invalid TaskAction reported valid or read-only")
	}

	// ClassifyCall + ResolveCallMetadata across all 5 actions.
	validCases := []struct {
		name       string
		input      string
		wantTarget string
		wantSE     core.SideEffect
	}{
		{"list", `{"action":"list"}`, "task:list", core.SideEffectReadOnly},
		{"list_include_finished", `{"action":"list","include_finished":true}`, "task:list", core.SideEffectReadOnly},
		{"status", `{"action":"status","task_id":"tsk_01"}`, "task:tsk_01:status", core.SideEffectReadOnly},
		{"output", `{"action":"output","task_id":"tsk_01","offset":128,"limit_bytes":4096}`, "task:tsk_01:output", core.SideEffectReadOnly},
		{"input", `{"action":"input","task_id":"tsk_01","data":"yes"}`, "task:tsk_01:input", core.SideEffectMutating},
		{"input_without_data_still_classifies_mutating", `{"action":"input","task_id":"tsk_01"}`, "task:tsk_01:input", core.SideEffectMutating},
		{"stop", `{"action":"stop","task_id":"tsk_01"}`, "task:tsk_01:stop", core.SideEffectMutating},
		{"wait", `{"action":"wait","task_id":"tsk_01"}`, "task:tsk_01:wait", core.SideEffectReadOnly},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			meta, err := core.ResolveCallMetadata(ctx, tt, core.Call{
				ToolName: tools.ToolNameTask,
				Input:    json.RawMessage(tc.input),
			})
			if err != nil {
				t.Fatalf("ResolveCallMetadata(%s) err = %v", tc.input, err)
			}
			if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != tc.wantSE {
				t.Fatalf("meta = %+v, want target=%q side_effect=%q", meta, tc.wantTarget, tc.wantSE)
			}
		})
	}

	// Invalid calls fail closed with ErrInvalidTaskRequest + SideEffectUnknown.
	invalidCases := []struct {
		name  string
		input string
	}{
		{"empty", ``},
		{"non_object", `[]`},
		{"malformed_json", `{"action":`},
		{"trailing_json", `{"action":"list"}{"extra":1}`},
		{"missing_action", `{}`},
		{"unknown_action", `{"action":"kill","task_id":"tsk_1"}`},
		{"list_with_task_id", `{"action":"list","task_id":"tsk_1"}`},
		{"status_missing_task_id", `{"action":"status"}`},
		{"output_missing_task_id", `{"action":"output"}`},
		{"input_missing_task_id", `{"action":"input","data":"hi"}`},
		{"stop_missing_task_id", `{"action":"stop"}`},
		{"task_id_with_space", `{"action":"status","task_id":"tsk 1"}`},
		{"task_id_with_colon_spoof", `{"action":"stop","task_id":"tsk_1:status"}`},
		{"task_id_with_slash", `{"action":"status","task_id":"../tsk_1"}`},
		{"task_id_with_control_char", `{"action":"status","task_id":"tsk\n1"}`},
		{"unknown_field_taskId", `{"action":"status","taskId":"tsk_1"}`},
		{"unknown_field_includeFinished", `{"action":"list","includeFinished":true}`},
	}
	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			meta, err := core.ResolveCallMetadata(ctx, tt, core.Call{
				ToolName: tools.ToolNameTask,
				Input:    json.RawMessage(tc.input),
			})
			if !errors.Is(err, tools.ErrInvalidTaskRequest) {
				t.Fatalf("ResolveCallMetadata(%s) err = %v, want ErrInvalidTaskRequest", tc.name, err)
			}
			if meta.SideEffect != core.SideEffectUnknown {
				t.Fatalf("failed ClassifyCall side_effect = %q, want unknown", meta.SideEffect)
			}
		})
	}

	// Nil and canceled contexts.
	var nilCtx context.Context
	if meta, err := tt.ClassifyCall(nilCtx, core.Call{Input: json.RawMessage(`{"action":"list"}`)}); err != nil || meta.ResolvedTarget != "task:list" {
		t.Fatalf("ClassifyCall(nilCtx) = (%+v, %v)", meta, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tt.ClassifyCall(canceledCtx, core.Call{Input: json.RawMessage(`{"action":"list"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClassifyCall(canceled) err = %v, want context.Canceled", err)
	}
}

func TestTaskTool_ExecuteAllFiveActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	started := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	finished := started.Add(4 * time.Second)

	var (
		capturedList   tools.ListTasksRequest
		capturedGet    tools.GetTaskRequest
		capturedOutput tools.ReadTaskOutputRequest
		capturedInputs []tools.WriteTaskInputRequest
		capturedStop   tools.StopTaskRequest
		listMode       string
	)

	mgr := stubTaskManager{
		listFn: func(_ context.Context, req tools.ListTasksRequest) (tools.ListTasksResult, error) {
			capturedList = req
			switch listMode {
			case "empty":
				return tools.ListTasksResult{}, nil
			default:
				return tools.ListTasksResult{
					Tasks: []tools.TaskInfo{
						{
							TaskID:      "tsk_dev",
							Kind:        "bash",
							Status:      tools.TaskStatusRunning,
							Daemon:      true,
							DurationMs:  5200,
							OutputBytes: 1024,
							Cwd:         "/repo/web",
							Command:     "npm run dev\n--port 5173",
						},
						{
							TaskID:      "tsk_test",
							Kind:        "bash",
							Status:      tools.TaskStatusExited,
							ExitCode:    intPtr(0),
							DurationMs:  4000,
							OutputBytes: 256,
							Command:     "go test ./...",
						},
					},
				}, nil
			}
		},
		getFn: func(_ context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
			capturedGet = req
			return tools.TaskInfo{
				TaskID:      req.TaskID,
				Kind:        "bash",
				SessionID:   req.SessionID,
				Status:      tools.TaskStatusFailed,
				ExitCode:    intPtr(1),
				Daemon:      false,
				StartedAt:   started,
				FinishedAt:  &finished,
				DurationMs:  4000,
				OutputBytes: 512,
				Cwd:         "/repo",
				Command:     "go test ./pkg/core",
				Error:       "exit status 1",
			}, nil
		},
		outputFn: func(_ context.Context, req tools.ReadTaskOutputRequest) (tools.ReadTaskOutputResult, error) {
			capturedOutput = req
			switch req.TaskID {
			case "tsk_trunc":
				return tools.ReadTaskOutputResult{
					TaskID:     req.TaskID,
					Status:     tools.TaskStatusRunning,
					Output:     "line 1\nline 2\n",
					Offset:     req.Offset,
					NextOffset: req.Offset + 14,
					TotalBytes: 100,
					EOF:        false,
					Truncated:  true,
				}, nil
			case "tsk_quiet":
				return tools.ReadTaskOutputResult{
					TaskID:     req.TaskID,
					Status:     tools.TaskStatusRunning,
					Offset:     50,
					NextOffset: 50,
					TotalBytes: 50,
					EOF:        false,
				}, nil
			case "tsk_evicted_eof":
				return tools.ReadTaskOutputResult{
					TaskID:     req.TaskID,
					Status:     tools.TaskStatusExited,
					Output:     "tail only\n",
					Offset:     1024,
					NextOffset: 1034,
					TotalBytes: 1034,
					EOF:        true,
					Truncated:  true,
				}, nil
			default:
				return tools.ReadTaskOutputResult{
					TaskID:     req.TaskID,
					Status:     tools.TaskStatusExited,
					Output:     "done!\n",
					Offset:     req.Offset,
					NextOffset: req.Offset + 6,
					TotalBytes: req.Offset + 6,
					EOF:        true,
				}, nil
			}
		},
		inputFn: func(_ context.Context, req tools.WriteTaskInputRequest) (tools.WriteTaskInputResult, error) {
			capturedInputs = append(capturedInputs, req)
			if req.TaskID == "tsk_zero_bytes" {
				return tools.WriteTaskInputResult{Status: tools.TaskStatusRunning}, nil
			}
			return tools.WriteTaskInputResult{
				TaskID:       req.TaskID,
				Status:       tools.TaskStatusRunning,
				BytesWritten: len(req.Data),
			}, nil
		},
		stopFn: func(_ context.Context, req tools.StopTaskRequest) (tools.TaskInfo, error) {
			capturedStop = req
			if req.TaskID == "tsk_default_stop" {
				return tools.TaskInfo{TaskID: req.TaskID}, nil
			}
			return tools.TaskInfo{
				TaskID:      req.TaskID,
				Status:      tools.TaskStatusStopped,
				ExitCode:    intPtr(143),
				Daemon:      true,
				DurationMs:  9800,
				OutputBytes: 4096,
			}, nil
		},
	}
	tt := tools.NewTaskTool(mgr)

	// 1) list: empty (default & include_finished) and populated.
	listMode = "empty"
	emptyRunning, err := tt.Execute(ctx, core.Call{SessionID: "sess_t", Input: json.RawMessage(`{"action":"list"}`)})
	if err != nil || emptyRunning.IsError || capturedList.SessionID != "sess_t" || capturedList.IncludeFinished {
		t.Fatalf("empty list = (%+v, %v), req=%+v", emptyRunning, err, capturedList)
	}
	if emptyRunning.Metadata["count"] != "0" || !strings.Contains(emptyRunning.Output, "include_finished=true") {
		t.Fatalf("empty running list output/meta unexpected: %+v", emptyRunning)
	}

	emptyAll, err := tt.Execute(ctx, core.Call{SessionID: "sess_t", Input: json.RawMessage(`{"action":"list","include_finished":true}`)})
	if err != nil || emptyAll.IsError || !capturedList.IncludeFinished || !strings.Contains(emptyAll.Output, "(no tasks)") {
		t.Fatalf("empty all list = (%+v, %v), req=%+v", emptyAll, err, capturedList)
	}

	listMode = "populated"
	listRes, err := tt.Execute(ctx, core.Call{SessionID: "sess_t", Input: json.RawMessage(`{"action":"list","include_finished":true}`)})
	if err != nil || listRes.IsError || listRes.Metadata["count"] != "2" || listRes.Metadata["target"] != "task:list" {
		t.Fatalf("populated list = (%+v, %v)", listRes, err)
	}
	for _, want := range []string{"task_id=tsk_dev status=running daemon=true", "npm run dev --port 5173", "task_id=tsk_test status=exited daemon=false"} {
		if !strings.Contains(listRes.Output, want) {
			t.Errorf("list output missing %q:\n%s", want, listRes.Output)
		}
	}

	// 2) status.
	statusRes, err := tt.Execute(ctx, core.Call{SessionID: "sess_t", Input: json.RawMessage(`{"action":"status","task_id":"tsk_fail"}`)})
	if err != nil || statusRes.IsError {
		t.Fatalf("status = (%+v, %v)", statusRes, err)
	}
	if capturedGet.SessionID != "sess_t" || capturedGet.TaskID != "tsk_fail" {
		t.Fatalf("capturedGet = %+v", capturedGet)
	}
	if statusRes.Metadata["status"] != "failed" || statusRes.Metadata["exit_code"] != "1" || statusRes.Metadata["target"] != "task:tsk_fail:status" {
		t.Fatalf("status metadata = %+v", statusRes.Metadata)
	}
	for _, want := range []string{"action: status", "task_id: tsk_fail", "status: failed", "exit_code: 1", "duration_ms: 4000", "2026-12-16T10:00:00Z", "2026-12-16T10:00:04Z", "exit status 1"} {
		if !strings.Contains(statusRes.Output, want) {
			t.Errorf("status output missing %q:\n%s", want, statusRes.Output)
		}
	}

	// 3) output: truncated chunk, quiet running poll, and EOF.
	truncOut, err := tt.Execute(ctx, core.Call{SessionID: "sess_t", Input: json.RawMessage(`{"action":"output","task_id":"tsk_trunc","offset":10,"limit_bytes":14}`)})
	if err != nil || truncOut.IsError {
		t.Fatalf("truncated output = (%+v, %v)", truncOut, err)
	}
	if capturedOutput.SessionID != "sess_t" || capturedOutput.TaskID != "tsk_trunc" || capturedOutput.Offset != 10 || capturedOutput.LimitBytes != 14 {
		t.Fatalf("capturedOutput = %+v", capturedOutput)
	}
	if truncOut.Metadata["offset"] != "10" || truncOut.Metadata["next_offset"] != "24" || truncOut.Metadata["truncated"] != "true" || truncOut.Metadata["eof"] != "false" {
		t.Fatalf("truncated output meta = %+v", truncOut.Metadata)
	}
	if !strings.Contains(truncOut.Output, "pass offset=24 to continue") || !strings.Contains(truncOut.Output, "line 1\nline 2") {
		t.Fatalf("truncated output body unexpected:\n%s", truncOut.Output)
	}

	quietOut, err := tt.Execute(ctx, core.Call{Input: json.RawMessage(`{"action":"output","task_id":"tsk_quiet","offset":50}`)})
	if err != nil || quietOut.IsError || !strings.Contains(quietOut.Output, "pass offset=50 to read new output") || !strings.Contains(quietOut.Output, "output: (no new output)") {
		t.Fatalf("quiet output = (%+v, %v)", quietOut, err)
	}

	eofOut, err := tt.Execute(ctx, core.Call{Input: json.RawMessage(`{"action":"output","task_id":"tsk_done","offset":20}`)})
	if err != nil || eofOut.IsError || eofOut.Metadata["eof"] != "true" || !strings.Contains(eofOut.Output, "(eof)") || !strings.Contains(eofOut.Output, "done!") {
		t.Fatalf("eof output = (%+v, %v)", eofOut, err)
	}

	evictedEOF, err := tt.Execute(ctx, core.Call{Input: json.RawMessage(`{"action":"output","task_id":"tsk_evicted_eof","offset":0}`)})
	if err != nil || evictedEOF.IsError || evictedEOF.Metadata["eof"] != "true" || evictedEOF.Metadata["truncated"] != "true" || !strings.Contains(evictedEOF.Output, "(truncated; eof)") || strings.Contains(evictedEOF.Output, "pass offset=") {
		t.Fatalf("evicted EOF output = (%+v, %v)", evictedEOF, err)
	}

	// 4) input: default append_newline, already-terminated newline, empty Enter, explicit false, and truthful zero bytes_written.
	inputCases := []struct {
		input      string
		wantData   string
		wantBytes  string
		wantAppend string
	}{
		{`{"action":"input","task_id":"tsk_1","data":"yes"}`, "yes\n", "4", "true"},
		{`{"action":"input","task_id":"tsk_1","data":"yes\n"}`, "yes\n", "4", "true"},
		{`{"action":"input","task_id":"tsk_1","data":""}`, "\n", "1", "true"},
		{`{"action":"input","task_id":"tsk_1","data":"raw","append_newline":false}`, "raw", "3", "false"},
		{`{"action":"input","task_id":"tsk_zero_bytes","data":"ok"}`, "ok\n", "0", "true"},
	}
	for i, tc := range inputCases {
		r, err := tt.Execute(ctx, core.Call{SessionID: "sess_in", Input: json.RawMessage(tc.input)})
		if err != nil || r.IsError {
			t.Fatalf("input[%d] = (%+v, %v)", i, r, err)
		}
		if capturedInputs[i].SessionID != "sess_in" || capturedInputs[i].Data != tc.wantData {
			t.Fatalf("input[%d] captured = %+v, want data=%q", i, capturedInputs[i], tc.wantData)
		}
		if r.Metadata["bytes_written"] != tc.wantBytes || r.Metadata["append_newline"] != tc.wantAppend {
			t.Fatalf("input[%d] metadata = %+v, want bytes=%s append=%s", i, r.Metadata, tc.wantBytes, tc.wantAppend)
		}
		if !strings.Contains(r.Output, "bytes_written: "+tc.wantBytes) {
			t.Fatalf("input[%d] output missing bytes_written: %s:\n%s", i, tc.wantBytes, r.Output)
		}
	}

	// 5) stop: populated snapshot and empty-status fallback to stopped.
	stopRes, err := tt.Execute(ctx, core.Call{SessionID: "sess_s", Input: json.RawMessage(`{"action":"stop","task_id":"tsk_dev"}`)})
	if err != nil || stopRes.IsError || capturedStop.SessionID != "sess_s" || capturedStop.TaskID != "tsk_dev" {
		t.Fatalf("stop = (%+v, %v), req=%+v", stopRes, err, capturedStop)
	}
	if stopRes.Metadata["status"] != "stopped" || stopRes.Metadata["exit_code"] != "143" || stopRes.Metadata["daemon"] != "true" {
		t.Fatalf("stop metadata = %+v", stopRes.Metadata)
	}
	defaultStop, err := tt.Execute(ctx, core.Call{Input: json.RawMessage(`{"action":"stop","task_id":"tsk_default_stop"}`)})
	if err != nil || defaultStop.IsError || defaultStop.Metadata["status"] != "stopped" {
		t.Fatalf("default stop = (%+v, %v)", defaultStop, err)
	}
}

func TestTaskTool_ValidationErrorsNilManagerAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil manager returns capability_unavailable for every valid action without panicking.
	unwired := tools.NewTaskTool(nil)
	for _, raw := range []string{
		`{"action":"list"}`,
		`{"action":"status","task_id":"tsk_1"}`,
		`{"action":"output","task_id":"tsk_1"}`,
		`{"action":"input","task_id":"tsk_1","data":"hi"}`,
		`{"action":"stop","task_id":"tsk_1"}`,
	} {
		r, err := unwired.Execute(ctx, core.Call{ToolName: tools.ToolNameTask, Input: json.RawMessage(raw)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != "capability_unavailable" {
			t.Fatalf("unwired Execute(%s) = (%+v, %v), want capability_unavailable", raw, r, err)
		}
	}

	// Validation errors never reach BackgroundTaskManager.
	backendCalls := 0
	neverCall := stubTaskManager{
		listFn: func(context.Context, tools.ListTasksRequest) (tools.ListTasksResult, error) {
			backendCalls++
			return tools.ListTasksResult{}, nil
		},
		getFn: func(context.Context, tools.GetTaskRequest) (tools.TaskInfo, error) {
			backendCalls++
			return tools.TaskInfo{}, nil
		},
		outputFn: func(context.Context, tools.ReadTaskOutputRequest) (tools.ReadTaskOutputResult, error) {
			backendCalls++
			return tools.ReadTaskOutputResult{}, nil
		},
		inputFn: func(context.Context, tools.WriteTaskInputRequest) (tools.WriteTaskInputResult, error) {
			backendCalls++
			return tools.WriteTaskInputResult{}, nil
		},
		stopFn: func(context.Context, tools.StopTaskRequest) (tools.TaskInfo, error) {
			backendCalls++
			return tools.TaskInfo{}, nil
		},
	}
	guarded := tools.NewTaskTool(neverCall)
	badArgs := []string{
		`{}`,
		`{"action":"bogus"}`,
		`{"action":"list","task_id":"tsk_1"}`,
		`{"action":"status"}`,
		`{"action":"status","task_id":"tsk_1","include_finished":true}`,
		`{"action":"status","task_id":"tsk_1","offset":0}`,
		`{"action":"status","task_id":"tsk_1","limit_bytes":10}`,
		`{"action":"status","task_id":"tsk_1","data":"x"}`,
		`{"action":"status","task_id":"tsk_1","append_newline":false}`,
		`{"action":"output","task_id":"tsk_1","offset":-1}`,
		`{"action":"output","task_id":"tsk_1","limit_bytes":0}`,
		`{"action":"output","task_id":"tsk_1","limit_bytes":-5}`,
		`{"action":"input","task_id":"tsk_1"}`,
		`{"action":"input","task_id":"tsk_1","data":"","append_newline":false}`,
		`{"action":"stop","task_id":"tsk_1","data":"y"}`,
		`{"action":"list","extraField":1}`,
	}
	for _, raw := range badArgs {
		r, err := guarded.Execute(ctx, core.Call{ToolName: tools.ToolNameTask, Input: json.RawMessage(raw)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != "invalid_arguments" {
			t.Fatalf("invalid Execute(%s) = (%+v, %v), want invalid_arguments", raw, r, err)
		}
	}
	if backendCalls != 0 {
		t.Fatalf("invalid arguments invoked backend %d times, want 0", backendCalls)
	}

	// Backend error classification across actions.
	errMgr := stubTaskManager{
		listFn: func(_ context.Context, _ tools.ListTasksRequest) (tools.ListTasksResult, error) {
			return tools.ListTasksResult{}, fmt.Errorf("%w: process table unavailable", tools.ErrCapabilityUnavailable)
		},
		getFn: func(_ context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
			if req.TaskID == "fs_missing" {
				return tools.TaskInfo{}, fs.ErrNotExist
			}
			return tools.TaskInfo{}, tools.ErrTaskNotFound
		},
		outputFn: func(_ context.Context, req tools.ReadTaskOutputRequest) (tools.ReadTaskOutputResult, error) {
			if req.TaskID == "bad_offset" {
				return tools.ReadTaskOutputResult{}, fmt.Errorf("%w: offset out of range", tools.ErrInvalidTaskRequest)
			}
			return tools.ReadTaskOutputResult{}, fmt.Errorf("read ring buffer: %w", context.DeadlineExceeded)
		},
		inputFn: func(_ context.Context, _ tools.WriteTaskInputRequest) (tools.WriteTaskInputResult, error) {
			return tools.WriteTaskInputResult{}, tools.ErrTaskNotRunning
		},
		stopFn: func(_ context.Context, req tools.StopTaskRequest) (tools.TaskInfo, error) {
			if req.TaskID == "already_done" {
				return tools.TaskInfo{}, tools.ErrTaskNotRunning
			}
			return tools.TaskInfo{}, errors.New("killpg failed")
		},
	}
	errTT := tools.NewTaskTool(errMgr)
	for _, tc := range []struct {
		input    string
		wantCode string
	}{
		{`{"action":"list"}`, "capability_unavailable"},
		{`{"action":"status","task_id":"missing"}`, "not_found"},
		{`{"action":"status","task_id":"fs_missing"}`, "not_found"},
		{`{"action":"output","task_id":"bad_offset"}`, "invalid_arguments"},
		{`{"action":"output","task_id":"sub_timeout"}`, "task_failed"},
		{`{"action":"input","task_id":"done_1","data":"hi"}`, "not_running"},
		{`{"action":"stop","task_id":"already_done"}`, "not_running"},
		{`{"action":"stop","task_id":"boom"}`, "task_failed"},
	} {
		r, err := errTT.Execute(ctx, core.Call{ToolName: tools.ToolNameTask, Input: json.RawMessage(tc.input)})
		if err != nil {
			t.Fatalf("Execute(%s) returned fatal err %v, want tool error result", tc.input, err)
		}
		if !r.IsError || r.Metadata["error_code"] != tc.wantCode {
			t.Fatalf("Execute(%s) = %+v, want error_code=%q", tc.input, r, tc.wantCode)
		}
	}

	// Pre-canceled and mid-call canceled contexts propagate context.Canceled.
	preCanceled, cancelPre := context.WithCancel(ctx)
	cancelPre()
	if _, err := errTT.Execute(preCanceled, core.Call{Input: json.RawMessage(`{"action":"list"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Execute err = %v, want context.Canceled", err)
	}

	execCtx, cancelExec := context.WithCancel(ctx)
	cancelTT := tools.NewTaskTool(stubTaskManager{
		stopFn: func(c context.Context, _ tools.StopTaskRequest) (tools.TaskInfo, error) {
			cancelExec()
			return tools.TaskInfo{}, c.Err()
		},
	})
	if _, err := cancelTT.Execute(execCtx, core.Call{Input: json.RawMessage(`{"action":"stop","task_id":"tsk_1"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-call canceled Execute err = %v, want context.Canceled", err)
	}
}

// TestInvariant_BashAndTaskProfilePolicyAndActionExecutor guards Issue #5 §3.2 #2 and #155:
//   - TaskTool has static SideEffectUnknown and per-call CallClassifier classification so
//     core.NewProfilePolicyHook(core.WithAllowReadOnlyUnknown("task")) permits readonly
//     list/status/output while blocking input/stop and bash.
//   - ActionExecutor persists SideEffect=false only for read-only task actions (enabling
//     concurrent execution and safe crash-recovery rerun) and SideEffect=true for mutating
//     task actions and bash (strict serial execution, never auto-rerun on crash recovery).
func TestInvariant_BashAndTaskProfilePolicyAndActionExecutor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		bashCalls    atomic.Int32
		taskMutCalls atomic.Int32
	)
	bt := tools.NewBashTool(stubCommandExecutor{fn: func(_ context.Context, req tools.RunBashRequest) (tools.RunBashResult, error) {
		bashCalls.Add(1)
		return tools.RunBashResult{
			TaskID:   "tsk_run_1",
			Status:   tools.TaskStatusExited,
			ExitCode: intPtr(0),
			Output:   "ran: " + req.Command + "\n",
		}, nil
	}})

	// Rendezvous channels used in the concurrent full-profile read-only step below.
	var concurrentGate atomic.Bool
	entered := make(chan struct{}, 3)
	release := make(chan struct{})

	tt := tools.NewTaskTool(stubTaskManager{
		listFn: func(c context.Context, _ tools.ListTasksRequest) (tools.ListTasksResult, error) {
			if concurrentGate.Load() {
				select {
				case entered <- struct{}{}:
				case <-c.Done():
					return tools.ListTasksResult{}, c.Err()
				}
				select {
				case <-release:
				case <-c.Done():
					return tools.ListTasksResult{}, c.Err()
				}
			}
			return tools.ListTasksResult{Tasks: []tools.TaskInfo{{TaskID: "tsk_1", Status: tools.TaskStatusRunning}}}, nil
		},
		getFn: func(c context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
			if concurrentGate.Load() {
				select {
				case entered <- struct{}{}:
				case <-c.Done():
					return tools.TaskInfo{}, c.Err()
				}
				select {
				case <-release:
				case <-c.Done():
					return tools.TaskInfo{}, c.Err()
				}
			}
			return tools.TaskInfo{TaskID: req.TaskID, Status: tools.TaskStatusRunning}, nil
		},
		outputFn: func(c context.Context, req tools.ReadTaskOutputRequest) (tools.ReadTaskOutputResult, error) {
			if concurrentGate.Load() {
				select {
				case entered <- struct{}{}:
				case <-c.Done():
					return tools.ReadTaskOutputResult{}, c.Err()
				}
				select {
				case <-release:
				case <-c.Done():
					return tools.ReadTaskOutputResult{}, c.Err()
				}
			}
			return tools.ReadTaskOutputResult{TaskID: req.TaskID, Status: tools.TaskStatusRunning, Output: "log\n", NextOffset: 4, TotalBytes: 4}, nil
		},
		inputFn: func(_ context.Context, req tools.WriteTaskInputRequest) (tools.WriteTaskInputResult, error) {
			taskMutCalls.Add(1)
			return tools.WriteTaskInputResult{TaskID: req.TaskID, Status: tools.TaskStatusRunning, BytesWritten: len(req.Data)}, nil
		},
		stopFn: func(_ context.Context, req tools.StopTaskRequest) (tools.TaskInfo, error) {
			taskMutCalls.Add(1)
			return tools.TaskInfo{TaskID: req.TaskID, Status: tools.TaskStatusStopped}, nil
		},
	})

	reg := core.NewRegistry()
	if err := reg.Register(tt, bt); err != nil {
		t.Fatalf("Registry.Register(task, bash) err = %v", err)
	}

	// 1) ToolProfile filtering behavior.
	fullDefs, err := reg.Filter(core.ToolProfileFull)
	if err != nil || !slices.Equal(defNames(fullDefs), []string{"bash", "task"}) {
		t.Fatalf("Filter(full) = (%v, %v), want [bash task]", defNames(fullDefs), err)
	}
	roDefaultDefs, err := reg.Filter(core.ToolProfileReadOnly)
	if err != nil || len(roDefaultDefs) != 0 {
		t.Fatalf("Filter(readonly default) = (%v, %v), want []", defNames(roDefaultDefs), err)
	}
	// Even if someone passes "bash" to WithAllowReadOnlyUnknown, SideEffectMutating can never pass readonly.
	roAllowDefs, err := reg.Filter(core.ToolProfileReadOnly, core.WithAllowReadOnlyUnknown(tools.ToolNameTask, tools.ToolNameBash))
	if err != nil || !slices.Equal(defNames(roAllowDefs), []string{"task"}) {
		t.Fatalf("Filter(readonly + allow task,bash) = (%v, %v), want [task]", defNames(roAllowDefs), err)
	}
	dreamAllowDefs, err := reg.Filter(core.ToolProfileDream, core.WithAllowReadOnlyUnknown(tools.ToolNameTask))
	if err != nil || !slices.Equal(defNames(dreamAllowDefs), []string{"task"}) {
		t.Fatalf("Filter(dream + allow task) = (%v, %v), want [task]", defNames(dreamAllowDefs), err)
	}

	// 2) Direct ResolveCallMetadata + NewProfilePolicyHook(WithAllowReadOnlyUnknown("task")) matrix.
	allowTaskHook := core.NewProfilePolicyHook(core.WithAllowReadOnlyUnknown(tools.ToolNameTask))
	defaultHook := core.NewProfilePolicyHook()

	policyCases := []struct {
		name       string
		hook       core.PolicyHook
		profile    core.ToolProfile
		tool       core.Tool
		input      string
		wantTarget string
		wantSE     core.SideEffect
		wantAllow  bool
	}{
		{"readonly_allows_task_list", allowTaskHook, core.ToolProfileReadOnly, tt, `{"action":"list"}`, "task:list", core.SideEffectReadOnly, true},
		{"readonly_allows_task_status", allowTaskHook, core.ToolProfileReadOnly, tt, `{"action":"status","task_id":"tsk_1"}`, "task:tsk_1:status", core.SideEffectReadOnly, true},
		{"readonly_allows_task_output", allowTaskHook, core.ToolProfileReadOnly, tt, `{"action":"output","task_id":"tsk_1"}`, "task:tsk_1:output", core.SideEffectReadOnly, true},
		{"readonly_denies_task_input", allowTaskHook, core.ToolProfileReadOnly, tt, `{"action":"input","task_id":"tsk_1","data":"y"}`, "task:tsk_1:input", core.SideEffectMutating, false},
		{"readonly_denies_task_stop", allowTaskHook, core.ToolProfileReadOnly, tt, `{"action":"stop","task_id":"tsk_1"}`, "task:tsk_1:stop", core.SideEffectMutating, false},
		{"readonly_denies_bash", allowTaskHook, core.ToolProfileReadOnly, bt, `{"command":"ls"}`, "bash:ls", core.SideEffectMutating, false},
		{"readonly_denies_bash_daemon", allowTaskHook, core.ToolProfileReadOnly, bt, `{"command":"npm run dev","daemon":true}`, "bash:daemon:npm run dev", core.SideEffectMutating, false},
		{"readonly_default_without_allowlist_denies_task_list", defaultHook, core.ToolProfileReadOnly, tt, `{"action":"list"}`, "task:list", core.SideEffectReadOnly, false},
		{"dream_allows_task_output", allowTaskHook, core.ToolProfileDream, tt, `{"action":"output","task_id":"tsk_1"}`, "task:tsk_1:output", core.SideEffectReadOnly, true},
		{"dream_denies_task_stop", allowTaskHook, core.ToolProfileDream, tt, `{"action":"stop","task_id":"tsk_1"}`, "task:tsk_1:stop", core.SideEffectMutating, false},
		{"dream_denies_bash", allowTaskHook, core.ToolProfileDream, bt, `{"command":"ls"}`, "bash:ls", core.SideEffectMutating, false},
		{"full_allows_task_input", allowTaskHook, core.ToolProfileFull, tt, `{"action":"input","task_id":"tsk_1","data":"y"}`, "task:tsk_1:input", core.SideEffectMutating, true},
		{"full_allows_task_stop", allowTaskHook, core.ToolProfileFull, tt, `{"action":"stop","task_id":"tsk_1"}`, "task:tsk_1:stop", core.SideEffectMutating, true},
		{"full_allows_bash", allowTaskHook, core.ToolProfileFull, bt, `{"command":"go test ./..."}`, "bash:go test ./...", core.SideEffectMutating, true},
	}

	for _, tc := range policyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := core.Call{ToolUseID: "u1", ToolName: tc.tool.Name(), Input: json.RawMessage(tc.input)}
			meta, err := core.ResolveCallMetadata(ctx, tc.tool, call)
			if err != nil {
				t.Fatalf("ResolveCallMetadata err = %v", err)
			}
			if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != tc.wantSE {
				t.Fatalf("meta = %+v, want target=%q se=%q", meta, tc.wantTarget, tc.wantSE)
			}
			def, err := core.DefinitionOf(tc.tool)
			if err != nil {
				t.Fatalf("DefinitionOf err = %v", err)
			}
			dec, err := tc.hook.Evaluate(ctx, core.PolicyRequest{
				Call:                call,
				Definition:          def,
				Profile:             tc.profile,
				ResolvedTarget:      meta.ResolvedTarget,
				EffectiveSideEffect: meta.SideEffect,
			})
			if err != nil {
				t.Fatalf("PolicyHook.Evaluate err = %v", err)
			}
			if dec.IsAllowed() != tc.wantAllow {
				t.Fatalf("Evaluate(%s, %s, target=%s, se=%s) = %+v, wantAllow=%v", tc.profile, tc.tool.Name(), meta.ResolvedTarget, meta.SideEffect, dec, tc.wantAllow)
			}
		})
	}

	// 3) Real SQLite + ActionExecutor integration: readonly enforcement & concurrent read-only scheduling.
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateSession(ctx, store.Session{Title: "bash-task-policy"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store:      st,
		Tools:      reg,
		FilterOpts: []core.FilterOption{core.WithAllowReadOnlyUnknown(tools.ToolNameTask)},
	})
	if err != nil {
		t.Fatalf("NewActionExecutor: %v", err)
	}

	// Readonly run: task list/status/output succeed concurrently (SideEffect=false); task input/stop and bash are BLOCKED (SideEffect=true).
	roRun, err := st.CreateRun(ctx, store.Run{
		SessionID:   sess.ID,
		ToolProfile: string(core.ToolProfileReadOnly),
		Status:      store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun(readonly): %v", err)
	}
	roResults := executeTestStep(ctx, t, st, exec, roRun, 1, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_list", ToolName: "task", ToolInput: json.RawMessage(`{"action":"list"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_status", ToolName: "task", ToolInput: json.RawMessage(`{"action":"status","task_id":"tsk_1"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_output", ToolName: "task", ToolInput: json.RawMessage(`{"action":"output","task_id":"tsk_1"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_input", ToolName: "task", ToolInput: json.RawMessage(`{"action":"input","task_id":"tsk_1","data":"y"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_stop", ToolName: "task", ToolInput: json.RawMessage(`{"action":"stop","task_id":"tsk_1"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_bash", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"echo hi"}`)},
	})
	for i := range 3 {
		if roResults[i].IsError {
			t.Fatalf("readonly task action[%d] unexpectedly errored: %+v", i, roResults[i])
		}
	}
	for i := 3; i < 6; i++ {
		if !roResults[i].IsError || !strings.Contains(roResults[i].ToolOutput, "not allowed under profile") {
			t.Fatalf("mutating action[%d] under readonly should be denied: %+v", i, roResults[i])
		}
	}
	if bashCalls.Load() != 0 || taskMutCalls.Load() != 0 {
		t.Fatalf("blocked mutating calls reached backend: bash=%d taskMut=%d", bashCalls.Load(), taskMutCalls.Load())
	}

	roActs := listStepActions(ctx, t, st, roRun.ID, 1)
	wantTargets := []string{"task:list", "task:tsk_1:status", "task:tsk_1:output", "task:tsk_1:input", "task:tsk_1:stop", "bash:echo hi"}
	for i, a := range roActs {
		if a.ResolvedTarget != wantTargets[i] {
			t.Errorf("roActs[%d].ResolvedTarget = %q, want %q", i, a.ResolvedTarget, wantTargets[i])
		}
		wantSE := i >= 3
		if a.SideEffect != wantSE {
			t.Errorf("roActs[%d].SideEffect = %v, want %v", i, a.SideEffect, wantSE)
		}
		wantState := store.ActionStateAccepted
		if i >= 3 {
			wantState = store.ActionStateBlocked
		}
		if a.State != wantState {
			t.Errorf("roActs[%d].State = %q, want %q", i, a.State, wantState)
		}
	}

	// Full run: prove the 3 read-only task actions truly run concurrently in ActionExecutor.
	fullSess, err := st.CreateSession(ctx, store.Session{Title: "bash-task-full"})
	if err != nil {
		t.Fatalf("CreateSession(full): %v", err)
	}
	fullRun, err := st.CreateRun(ctx, store.Run{
		SessionID:   fullSess.ID,
		ToolProfile: string(core.ToolProfileFull),
		Status:      store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun(full): %v", err)
	}

	stepCtx, cancelStep := context.WithTimeout(ctx, 5*time.Second)
	var (
		wg           sync.WaitGroup
		enteredCount atomic.Int32
		gateTimedOut atomic.Bool
	)
	defer func() {
		cancelStep()
		wg.Wait()
	}()

	concurrentGate.Store(true)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 3 {
			select {
			case <-entered:
				enteredCount.Add(1)
			case <-stepCtx.Done():
				gateTimedOut.Store(true)
				close(release)
				return
			}
		}
		close(release)
	}()

	concResults := executeTestStep(stepCtx, t, st, exec, fullRun, 1, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_c1", ToolName: "task", ToolInput: json.RawMessage(`{"action":"list"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_c2", ToolName: "task", ToolInput: json.RawMessage(`{"action":"status","task_id":"tsk_1"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_c3", ToolName: "task", ToolInput: json.RawMessage(`{"action":"output","task_id":"tsk_1"}`)},
	})
	wg.Wait()
	cancelStep()
	concurrentGate.Store(false)
	if gateTimedOut.Load() || enteredCount.Load() != 3 {
		t.Fatalf("read-only task actions failed to reach concurrent barrier before timeout: entered=%d/3 timedOut=%v results=%+v", enteredCount.Load(), gateTimedOut.Load(), concResults)
	}
	for i, blk := range concResults {
		if blk.IsError {
			t.Fatalf("concurrent task read-only result[%d] errored: %+v", i, blk)
		}
	}

	// Verify the bounded barrier unblocks promptly on context deadline if concurrency were ever broken.
	unreleased := make(chan struct{})
	timeoutTT := tools.NewTaskTool(stubTaskManager{
		listFn: func(c context.Context, _ tools.ListTasksRequest) (tools.ListTasksResult, error) {
			select {
			case <-unreleased:
				return tools.ListTasksResult{}, nil
			case <-c.Done():
				return tools.ListTasksResult{}, c.Err()
			}
		},
	})
	shortCtx, cancelShort := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelShort()
	if _, err := timeoutTT.Execute(shortCtx, core.Call{ToolName: tools.ToolNameTask, Input: json.RawMessage(`{"action":"list"}`)}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked read-only task call on expired context err = %v, want context.DeadlineExceeded", err)
	}

	// Step 2 under full profile: bash + task input + task stop all execute and persist SideEffect=true.
	mutResults := executeTestStep(ctx, t, st, exec, fullRun, 2, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_m1", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"echo ok"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_m2", ToolName: "task", ToolInput: json.RawMessage(`{"action":"input","task_id":"tsk_1","data":"hello"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_m3", ToolName: "task", ToolInput: json.RawMessage(`{"action":"stop","task_id":"tsk_1"}`)},
	})
	for i, blk := range mutResults {
		if blk.IsError {
			t.Fatalf("full profile mutating result[%d] errored: %+v", i, blk)
		}
	}
	if bashCalls.Load() != 1 || taskMutCalls.Load() != 2 {
		t.Fatalf("expected bashCalls=1 taskMutCalls=2, got bash=%d taskMut=%d", bashCalls.Load(), taskMutCalls.Load())
	}
	mutActs := listStepActions(ctx, t, st, fullRun.ID, 2)
	for i, a := range mutActs {
		if !a.SideEffect || a.State != store.ActionStateAccepted {
			t.Fatalf("mutActs[%d] = (side_effect=%v, state=%q), want (true, ACCEPTED)", i, a.SideEffect, a.State)
		}
	}
}

func TestTaskTool_WaitAction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("running_task_emits_wait_signal", func(t *testing.T) {
		t.Parallel()
		var gotReq tools.GetTaskRequest
		tt := tools.NewTaskTool(stubTaskManager{
			getFn: func(_ context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
				gotReq = req
				return tools.TaskInfo{
					TaskID:    req.TaskID,
					SessionID: req.SessionID,
					Status:    tools.TaskStatusRunning,
					Command:   "go test ./...",
					StartedAt: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
				}, nil
			},
		})

		res, err := tt.Execute(ctx, core.Call{
			SessionID: "ses_wait",
			ToolName:  tools.ToolNameTask,
			Input:     json.RawMessage(`{"action":"wait","task_id":"tsk_run_1"}`),
		})
		if err != nil {
			t.Fatalf("Execute(wait running) err = %v", err)
		}
		if res.IsError {
			t.Fatalf("Execute(wait running) returned IsError=true: %+v", res)
		}
		if gotReq.SessionID != "ses_wait" || gotReq.TaskID != "tsk_run_1" {
			t.Fatalf("GetTask req = %+v, want (ses_wait, tsk_run_1)", gotReq)
		}
		if res.WaitForTaskID != "tsk_run_1" || res.ResolvedWaitForTaskID() != "tsk_run_1" {
			t.Fatalf("WaitForTaskID = %q (resolved=%q), want tsk_run_1", res.WaitForTaskID, res.ResolvedWaitForTaskID())
		}
		if res.Metadata["waiting"] != "true" || res.Metadata[core.MetadataKeyWaitForTaskID] != "tsk_run_1" || res.Metadata["action"] != "wait" {
			t.Fatalf("unexpected wait metadata: %+v", res.Metadata)
		}
		if !strings.Contains(res.Output, "waiting: true") || !strings.Contains(res.Output, "task_id: tsk_run_1") {
			t.Fatalf("unexpected wait output:\n%s", res.Output)
		}
	})

	t.Run("already_terminal_task_does_not_suspend", func(t *testing.T) {
		t.Parallel()
		exitCode := 0
		fin := time.Date(2026, 12, 18, 12, 1, 0, 0, time.UTC)
		tt := tools.NewTaskTool(stubTaskManager{
			getFn: func(_ context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
				return tools.TaskInfo{
					TaskID:     req.TaskID,
					Status:     tools.TaskStatusExited,
					ExitCode:   &exitCode,
					DurationMs: 250,
					FinishedAt: &fin,
				}, nil
			},
		})

		res, err := tt.Execute(ctx, core.Call{
			SessionID: "ses_wait",
			ToolName:  tools.ToolNameTask,
			Input:     json.RawMessage(`{"action":"wait","task_id":"tsk_done_1"}`),
		})
		if err != nil {
			t.Fatalf("Execute(wait terminal) err = %v", err)
		}
		if res.IsError {
			t.Fatalf("Execute(wait terminal) returned IsError=true: %+v", res)
		}
		if res.WaitForTaskID != "" || res.ResolvedWaitForTaskID() != "" {
			t.Fatalf("terminal task must not set WaitForTaskID, got %q", res.WaitForTaskID)
		}
		if res.Metadata["waiting"] != "false" || res.Metadata["status"] != "exited" || res.Metadata["exit_code"] != "0" {
			t.Fatalf("unexpected terminal wait metadata: %+v", res.Metadata)
		}
	})

	t.Run("not_found_and_invalid_params", func(t *testing.T) {
		t.Parallel()
		tt := tools.NewTaskTool(stubTaskManager{
			getFn: func(_ context.Context, _ tools.GetTaskRequest) (tools.TaskInfo, error) {
				return tools.TaskInfo{}, tools.ErrTaskNotFound
			},
		})

		notFoundRes, err := tt.Execute(ctx, core.Call{
			SessionID: "ses_wait",
			ToolName:  tools.ToolNameTask,
			Input:     json.RawMessage(`{"action":"wait","task_id":"tsk_missing"}`),
		})
		if err != nil || !notFoundRes.IsError || notFoundRes.Metadata["error_code"] != "not_found" || notFoundRes.WaitForTaskID != "" {
			t.Fatalf("Execute(wait missing) = (%+v, %v), want not_found error without WaitForTaskID", notFoundRes, err)
		}

		badParamRes, err := tt.Execute(ctx, core.Call{
			SessionID: "ses_wait",
			ToolName:  tools.ToolNameTask,
			Input:     json.RawMessage(`{"action":"wait","task_id":"tsk_1","offset":10}`),
		})
		if err != nil || !badParamRes.IsError || badParamRes.Metadata["error_code"] != "invalid_arguments" || badParamRes.WaitForTaskID != "" {
			t.Fatalf("Execute(wait with offset) = (%+v, %v), want invalid_arguments", badParamRes, err)
		}
	})
}

type taskWaitTestProvider struct {
	streamFn func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error)
}

func (p *taskWaitTestProvider) Name() string { return "anthropic" }
func (p *taskWaitTestProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	return p.streamFn(ctx, req)
}

func TestTaskTool_WaitActionWithRuntimeEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		taskDone   atomic.Bool
		modelCalls atomic.Int32
	)
	exitCode := 0
	tt := tools.NewTaskTool(stubTaskManager{
		getFn: func(_ context.Context, req tools.GetTaskRequest) (tools.TaskInfo, error) {
			if taskDone.Load() {
				return tools.TaskInfo{
					TaskID:   req.TaskID,
					Status:   tools.TaskStatusExited,
					ExitCode: &exitCode,
				}, nil
			}
			return tools.TaskInfo{
				TaskID:  req.TaskID,
				Status:  tools.TaskStatusRunning,
				Command: "go test ./...",
			}, nil
		},
	})

	prov := &taskWaitTestProvider{
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			ch := make(chan model.StreamEvent, 4)
			if modelCalls.Add(1) == 1 {
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_w1", ToolName: tools.ToolNameTask}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_w1", ToolName: tools.ToolNameTask, ToolInput: json.RawMessage(`{"action":"wait","task_id":"tsk_e2e_1"}`)}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil
			}
			var gotOut string
			for _, m := range req.Messages {
				if m.Role == model.RoleToolResult && len(m.Content) > 0 {
					gotOut = m.Content[0].ToolOutput
				}
			}
			ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "observed: " + gotOut}
			ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
			close(ch)
			return ch, nil
		},
	}

	spec := model.ModelSpec{
		Model: "claude-sonnet-4-5", Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages,
		ContextWindow: 200_000, MaxOutput: 4096,
	}
	rt, err := core.New(
		core.WithHome(t.TempDir()),
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Second),
		core.WithTools(tt),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "TaskToolWaitE2E"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "k-task-wait-e2e", SessionID: sess.ID, Text: "wait for tsk_e2e_1",
	}); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	// Wait until Run suspends on tsk_e2e_1.
	var runID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := rt.Store().ListRuns(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status == store.RunStatusRunning {
			if w, ok := store.ParseRunTaskWait(runs[0]); ok && w.TaskID == "tsk_e2e_1" {
				runID = runs[0].ID
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("timed out waiting for TaskTool(wait) to suspend Run")
	}

	taskDone.Store(true)
	notifyRes, err := rt.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    "tsk_e2e_1",
		SessionID: sess.ID,
		RunID:     runID,
		Status:    string(tools.TaskStatusExited),
		ExitCode:  &exitCode,
		Summary:   "e2e background task passed",
	})
	if err != nil || !notifyRes.Inserted || !notifyRes.Woken {
		t.Fatalf("NotifyTaskCompleted = (%+v, %v), want inserted & woken", notifyRes, err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run, err := rt.Store().GetRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == store.RunStatusCompleted {
			if run.Epoch != 2 || modelCalls.Load() != 2 {
				t.Fatalf("completed Run = (epoch=%d, modelCalls=%d), want (2, 2)", run.Epoch, modelCalls.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for Run %s to complete after TaskTool(wait) wakeup", runID)
}
