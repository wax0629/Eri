package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/tools"
)

type stubFileWriter struct {
	fn func(ctx context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error)
}

func (s stubFileWriter) WriteFile(ctx context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
	return s.fn(ctx, req)
}

func TestWriteTool_ClassifyCallAndNonWorkspaceRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	wt := tools.NewWriteTool(nil)
	schema := wt.Schema()
	schema[0] = 'X'
	if bytes.Equal(wt.Schema(), schema) {
		t.Fatalf("Schema() did not return an independent clone")
	}

	// Valid workspace paths (including canonical workspace: echo) resolve to workspace:<rel-path> with SideEffectMutating.
	for _, tc := range []struct {
		input      string
		wantTarget string
	}{
		{`{"path":"src/new.go","content":"package src"}`, "workspace:src/new.go"},
		{`{"path":"file://./docs/readme.md","content":"hi"}`, "workspace:docs/readme.md"},
		{`{"path":"workspace:src/new.go","content":"hi"}`, "workspace:src/new.go"},
		// #148: pi-aligned unfenced local paths.
		{`{"path":"../sibling/new.go","content":"hi"}`, "workspace:../sibling/new.go"},
		{`{"path":"/tmp/eri/out.txt","content":"hi"}`, "file:/tmp/eri/out.txt"},
		{`{"path":"~/notes.md","content":"hi"}`, "file:~/notes.md"},
	} {
		meta, err := core.ResolveCallMetadata(ctx, wt, core.Call{ToolName: tools.ToolNameWrite, Input: json.RawMessage(tc.input)})
		if err != nil {
			t.Fatalf("ResolveCallMetadata(%s) err = %v", tc.input, err)
		}
		if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != core.SideEffectMutating {
			t.Fatalf("meta = %+v, want target=%q mutating", meta, tc.wantTarget)
		}
	}

	// Non-workspace targets (both URI schemes and echoed canonical ResolvedTarget forms) must be rejected.
	nonWorkspace := []struct {
		target       string
		wantResolved string
	}{
		{"https://example.com/file.txt", "web:https://example.com/file.txt"},
		{"http://example.com/a", "web:http://example.com/a"},
		{"web:https://example.com/a", "web:https://example.com/a"},
		{"blob://act_123", "blob:act_123"},
		{"blob:act_123", "blob:act_123"},
		{"memory://global/MEMORY.md", "memory:global/MEMORY.md"},
		{"memory:global/MEMORY.md", "memory:global/MEMORY.md"},
		{"skill://dream/SKILL.md", "skill:dream/SKILL.md"},
		{"skill:dream/SKILL.md", "skill:dream/SKILL.md"},
	}
	for _, tc := range nonWorkspace {
		in, _ := json.Marshal(map[string]any{"path": tc.target, "content": "x"})
		directMeta, directErr := wt.ClassifyCall(ctx, core.Call{ToolName: tools.ToolNameWrite, Input: in})
		if !errors.Is(directErr, tools.ErrUnsupportedTargetKind) || directMeta.SideEffect != core.SideEffectUnknown || directMeta.ResolvedTarget != tc.wantResolved {
			t.Fatalf("direct ClassifyCall(%s) = (%+v, %v), want ErrUnsupportedTargetKind + unknown", tc.target, directMeta, directErr)
		}
		meta, err := core.ResolveCallMetadata(ctx, wt, core.Call{ToolName: tools.ToolNameWrite, Input: in})
		if !errors.Is(err, tools.ErrUnsupportedTargetKind) {
			t.Fatalf("ResolveCallMetadata(%s) err = %v, want ErrUnsupportedTargetKind", tc.target, err)
		}
		if meta.ResolvedTarget != tc.wantResolved || meta.SideEffect != core.SideEffectUnknown {
			t.Fatalf("ResolveCallMetadata(%s) meta = %+v, want target=%q unknown", tc.target, meta, tc.wantResolved)
		}
	}

	// Invalid path/JSON/single-colon/nested/unknown-field rejected with SideEffectUnknown.
	for _, raw := range []string{
		``,
		`{}`,
		`{"path":"file:relative.go","content":"x"}`,
		`{"path":"c:drive-relative.go","content":"x"}`,
		`{"path":"data:text/plain,hi","content":"x"}`,
		`{"path":"workspace:workspace:src/main.go","content":"x"}`,
		`{"path":"src/main.go","content":"x","expectedVersion":"v1"}`,
		`{"path":"src/main.go","content":"x","createOnly":true}`,
		`{"path":"src/main.go","content":"x"}{"extra":1}`,
	} {
		m, err := wt.ClassifyCall(ctx, core.Call{ToolName: tools.ToolNameWrite, Input: json.RawMessage(raw)})
		if !errors.Is(err, tools.ErrInvalidResourceTarget) || m.SideEffect != core.SideEffectUnknown {
			t.Fatalf("ClassifyCall(%s) = (%+v, %v), want ErrInvalidResourceTarget + unknown", raw, m, err)
		}
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := wt.ClassifyCall(canceledCtx, core.Call{Input: json.RawMessage(`{"path":"a.go","content":"x"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClassifyCall(canceled) err = %v, want context.Canceled", err)
	}
}

func TestWriteTool_ExecuteCreateOverwriteAndEmptyContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var lastReq tools.WriteFileRequest
	wt := tools.NewWriteTool(stubFileWriter{fn: func(_ context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
		lastReq = req
		return tools.WriteFileResult{
			Path:         req.Path,
			Version:      "sha256:newv2",
			Created:      req.CreateOnly,
			BytesWritten: len(req.Content),
			TotalLines:   1,
			EditDiffRef:  "diff_write_1",
			DiffSummary:  "+1 -0 lines",
		}, nil
	}})

	// Create new empty file (content="" is valid and distinct from missing content).
	res, err := wt.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameWrite,
		SessionID: "sess_w",
		Input:     json.RawMessage(`{"path":"./empty.txt","content":"","create_only":true}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("create empty file failed: res=%+v err=%v", res, err)
	}
	if lastReq.SessionID != "sess_w" || lastReq.Path != "empty.txt" || lastReq.Content != "" || !lastReq.CreateOnly {
		t.Fatalf("unexpected WriteFileRequest: %+v", lastReq)
	}
	if res.EditDiffRef != "diff_write_1" || res.Metadata["created"] != "true" || res.Metadata["version"] != "sha256:newv2" {
		t.Fatalf("unexpected write result: %+v", res)
	}
	if !strings.Contains(res.Output, "status: created") {
		t.Fatalf("output missing status: created:\n%s", res.Output)
	}

	// Overwrite with expected_version.
	updRes, err := wt.Execute(ctx, core.Call{
		ToolName: tools.ToolNameWrite,
		Input:    json.RawMessage(`{"path":"src/main.go","content":"package main\n","expected_version":"sha256:v1"}`),
	})
	if err != nil || updRes.IsError {
		t.Fatalf("update file failed: res=%+v err=%v", updRes, err)
	}
	if lastReq.ExpectedVersion != "sha256:v1" || lastReq.CreateOnly {
		t.Fatalf("unexpected update request: %+v", lastReq)
	}
	if !strings.Contains(updRes.Output, "status: updated") {
		t.Fatalf("output missing status: updated:\n%s", updRes.Output)
	}
}

// TestInvariant_WriteVersionConflictNeverSilentlyOverwrites guards Issue #5 §3.2 invariant 8:
// stale expected_version must be converted into a clear self-correcting error result without overwriting disk state.
func TestInvariant_WriteVersionConflictNeverSilentlyOverwrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	currentContent := "original v2 content"
	currentVersion := "sha256:v2"

	wt := tools.NewWriteTool(stubFileWriter{fn: func(_ context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
		if req.ExpectedVersion != "" && req.ExpectedVersion != currentVersion {
			return tools.WriteFileResult{}, &tools.VersionConflictError{
				Path:            req.Path,
				ExpectedVersion: req.ExpectedVersion,
				CurrentVersion:  currentVersion,
			}
		}
		currentContent = req.Content
		return tools.WriteFileResult{Path: req.Path, Version: "sha256:v3", BytesWritten: len(req.Content)}, nil
	}})

	res, err := wt.Execute(ctx, core.Call{
		ToolName: tools.ToolNameWrite,
		Input:    json.RawMessage(`{"path":"src/main.go","content":"stale overwrite","expected_version":"sha256:v1"}`),
	})
	if err != nil {
		t.Fatalf("expected self-correctable tool result, got Go error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected IsError=true on version conflict, got: %+v", res)
	}
	if currentContent != "original v2 content" {
		t.Fatalf("file was overwritten despite version conflict: %q", currentContent)
	}
	if res.Metadata["error_code"] != "version_conflict" || res.Metadata["expected_version"] != "sha256:v1" || res.Metadata["current_version"] != "sha256:v2" {
		t.Fatalf("unexpected conflict metadata: %+v", res.Metadata)
	}
	if !strings.Contains(res.Output, "Call read") || !strings.Contains(res.Output, "sha256:v2") {
		t.Fatalf("conflict output lacks actionable recovery hint:\n%s", res.Output)
	}

	// Missing-file version conflict distinguishes deletion from modification.
	missingErr := &tools.VersionConflictError{
		Path:            "deleted.go",
		ExpectedVersion: "sha256:v1",
		Missing:         true,
	}
	if !errors.Is(missingErr, tools.ErrVersionConflict) || !strings.Contains(missingErr.Error(), "no longer exists") {
		t.Fatalf("VersionConflictError(Missing) = %v", missingErr)
	}
	wtMissing := tools.NewWriteTool(stubFileWriter{fn: func(_ context.Context, _ tools.WriteFileRequest) (tools.WriteFileResult, error) {
		return tools.WriteFileResult{}, missingErr
	}})
	missRes, err := wtMissing.Execute(ctx, core.Call{
		ToolName: tools.ToolNameWrite,
		Input:    json.RawMessage(`{"path":"deleted.go","content":"x","expected_version":"sha256:v1"}`),
	})
	if err != nil || !missRes.IsError || missRes.Metadata["error_code"] != "version_conflict" || missRes.Metadata["file_missing"] != "true" || !strings.Contains(missRes.Output, "no longer exists") {
		t.Fatalf("missing version conflict result = (%+v, %v)", missRes, err)
	}
}

func TestWriteTool_ValidationAndErrorMappings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Unwired FileWriter returns capability_unavailable without panicking.
	unwired := tools.NewWriteTool(nil)
	res, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"a.go","content":"hi"}`)})
	if err != nil || !res.IsError || res.Metadata["error_code"] != "capability_unavailable" {
		t.Fatalf("unwired write = (%+v, %v), want capability_unavailable", res, err)
	}

	// Missing content field (as opposed to empty string) must fail validation.
	missContent, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"a.go"}`)})
	if err != nil || !missContent.IsError || missContent.Metadata["error_code"] != "invalid_arguments" {
		t.Fatalf("missing content = (%+v, %v), want invalid_arguments", missContent, err)
	}

	// create_only + expected_version conflict.
	bothFlags, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"a.go","content":"x","create_only":true,"expected_version":"v1"}`)})
	if err != nil || !bothFlags.IsError || bothFlags.Metadata["error_code"] != "invalid_arguments" {
		t.Fatalf("create_only + expected_version = (%+v, %v), want invalid_arguments", bothFlags, err)
	}

	// Non-workspace URI rejected in Execute as well.
	badScheme, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"blob://act_1","content":"x"}`)})
	if err != nil || !badScheme.IsError || badScheme.Metadata["error_code"] != "unsupported_target" {
		t.Fatalf("non-workspace target = (%+v, %v), want unsupported_target", badScheme, err)
	}

	// Unknown fields and concatenated JSON objects must be rejected before calling FileWriter (guards #5 §3.2 #8).
	backendCalls := 0
	guarded := tools.NewWriteTool(stubFileWriter{fn: func(_ context.Context, _ tools.WriteFileRequest) (tools.WriteFileResult, error) {
		backendCalls++
		return tools.WriteFileResult{}, nil
	}})
	for _, tc := range []struct {
		name     string
		input    string
		wantHint string
	}{
		{"typo_expectedVersion", `{"path":"src/main.go","content":"clobber","expectedVersion":"sha256:stale"}`, "expectedVersion"},
		{"typo_createOnly", `{"path":"src/main.go","content":"clobber","createOnly":true}`, "createOnly"},
		{"typo_create_ony", `{"path":"src/main.go","content":"clobber","create_ony":true}`, "create_ony"},
		{"concatenated_json", `{"path":"a.go","content":"x"}{"extra":1}`, "single JSON object"},
	} {
		r, err := guarded.Execute(ctx, core.Call{ToolName: tools.ToolNameWrite, Input: json.RawMessage(tc.input)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != "invalid_arguments" || !strings.Contains(r.Output, tc.wantHint) {
			t.Fatalf("%s: got (%+v, %v), want invalid_arguments containing %q", tc.name, r, err, tc.wantHint)
		}
	}
	if backendCalls != 0 {
		t.Fatalf("unknown/malformed inputs must never reach FileWriter, got %d calls", backendCalls)
	}

	// Backend error mappings.
	wt := tools.NewWriteTool(stubFileWriter{fn: func(_ context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
		switch req.Path {
		case "exists.go", " leading.txt":
			return tools.WriteFileResult{}, fs.ErrExist
		case "unavail.go":
			return tools.WriteFileResult{}, fmt.Errorf("%w: untrusted", tools.ErrCapabilityUnavailable)
		case "io.go":
			return tools.WriteFileResult{}, errors.New("disk full")
		case "sub_timeout.go":
			return tools.WriteFileResult{}, fmt.Errorf("lock wait timed out: %w", context.DeadlineExceeded)
		default:
			return tools.WriteFileResult{}, tools.ErrVersionConflict
		}
	}})

	for _, tc := range []struct {
		path     string
		wantCode string
	}{
		{"exists.go", "already_exists"},
		{"unavail.go", "capability_unavailable"},
		{"io.go", "write_failed"},
		{"sub_timeout.go", "write_failed"},
		{"bare_vc.go", "version_conflict"},
	} {
		r, err := wt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"` + tc.path + `","content":"x"}`)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != tc.wantCode {
			t.Fatalf("path %s = (%+v, %v), want error_code=%q", tc.path, r, err, tc.wantCode)
		}
	}

	// Retry hint preserves leading-space filenames via "./ " so re-calling read round-trips to the exact file.
	leadRes, err := wt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"./ leading.txt","content":"x","create_only":true}`)})
	if err != nil || !leadRes.IsError || !strings.Contains(leadRes.Output, `"./ leading.txt"`) {
		t.Fatalf("leading space retry hint = (%+v, %v), want quoted ./ leading.txt", leadRes, err)
	}
	roundtripTarget, err := tools.ParseResourceTarget("./ leading.txt")
	if err != nil || roundtripTarget.Locator != " leading.txt" {
		t.Fatalf("roundtrip leading-space target = (%+v, %v)", roundtripTarget, err)
	}

	// Caller context cancellation propagates as Go error.
	execCtx, cancel := context.WithCancel(ctx)
	cancelWT := tools.NewWriteTool(stubFileWriter{fn: func(c context.Context, _ tools.WriteFileRequest) (tools.WriteFileResult, error) {
		cancel()
		return tools.WriteFileResult{}, c.Err()
	}})
	if _, err := cancelWT.Execute(execCtx, core.Call{Input: json.RawMessage(`{"path":"a.go","content":"x"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write err = %v, want context.Canceled", err)
	}
}
