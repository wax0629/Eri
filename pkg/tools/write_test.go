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

	// Valid workspace paths resolve to workspace:<rel-path> with SideEffectMutating.
	for _, tc := range []struct {
		input      string
		wantTarget string
	}{
		{`{"path":"src/new.go","content":"package src"}`, "workspace:src/new.go"},
		{`{"path":"file://./docs/readme.md","content":"hi"}`, "workspace:docs/readme.md"},
	} {
		meta, err := core.ResolveCallMetadata(ctx, wt, core.Call{ToolName: tools.ToolNameWrite, Input: json.RawMessage(tc.input)})
		if err != nil {
			t.Fatalf("ResolveCallMetadata(%s) err = %v", tc.input, err)
		}
		if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != core.SideEffectMutating {
			t.Fatalf("meta = %+v, want target=%q mutating", meta, tc.wantTarget)
		}
	}

	// Non-workspace targets must be rejected by ClassifyCall with ErrUnsupportedTargetKind.
	nonWorkspace := []struct {
		target       string
		wantResolved string
	}{
		{"https://example.com/file.txt", "web:https://example.com/file.txt"},
		{"http://example.com/a", "web:http://example.com/a"},
		{"blob://act_123", "blob:act_123"},
		{"memory://global/MEMORY.md", "memory:global/MEMORY.md"},
		{"skill://dream/SKILL.md", "skill:dream/SKILL.md"},
	}
	for _, tc := range nonWorkspace {
		in, _ := json.Marshal(map[string]any{"path": tc.target, "content": "x"})
		meta, err := core.ResolveCallMetadata(ctx, wt, core.Call{ToolName: tools.ToolNameWrite, Input: in})
		if !errors.Is(err, tools.ErrUnsupportedTargetKind) {
			t.Fatalf("ClassifyCall(%s) err = %v, want ErrUnsupportedTargetKind", tc.target, err)
		}
		if meta.ResolvedTarget != tc.wantResolved || meta.SideEffect != core.SideEffectUnknown {
			t.Fatalf("ClassifyCall(%s) meta = %+v, want target=%q unknown", tc.target, meta, tc.wantResolved)
		}
	}

	// Invalid path/JSON rejected.
	for _, raw := range []string{``, `{}`, `{"path":"../escape.go","content":"x"}`, `{"path":"/etc/passwd","content":"x"}`} {
		if _, err := core.ResolveCallMetadata(ctx, wt, core.Call{ToolName: tools.ToolNameWrite, Input: json.RawMessage(raw)}); !errors.Is(err, tools.ErrInvalidResourceTarget) {
			t.Fatalf("ClassifyCall(%s) err = %v, want ErrInvalidResourceTarget", raw, err)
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

	// Backend error mappings.
	wt := tools.NewWriteTool(stubFileWriter{fn: func(_ context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
		switch req.Path {
		case "exists.go":
			return tools.WriteFileResult{}, fs.ErrExist
		case "unavail.go":
			return tools.WriteFileResult{}, fmt.Errorf("%w: untrusted", tools.ErrCapabilityUnavailable)
		case "io.go":
			return tools.WriteFileResult{}, errors.New("disk full")
		case "cancel.go":
			return tools.WriteFileResult{}, context.Canceled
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
		{"bare_vc.go", "version_conflict"},
	} {
		r, err := wt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"` + tc.path + `","content":"x"}`)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != tc.wantCode {
			t.Fatalf("path %s = (%+v, %v), want error_code=%q", tc.path, r, err, tc.wantCode)
		}
	}

	if _, err := wt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"cancel.go","content":"x"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write err = %v, want context.Canceled", err)
	}
}
