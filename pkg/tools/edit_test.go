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

type stubFileEditor struct {
	fn func(ctx context.Context, req tools.EditFileRequest) (tools.EditFileResult, error)
}

func (s stubFileEditor) EditFile(ctx context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
	return s.fn(ctx, req)
}

func TestEditTool_ClassifyCallAndNonWorkspaceRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	et := tools.NewEditTool(nil)
	schema := et.Schema()
	schema[0] = 'X'
	if bytes.Equal(et.Schema(), schema) {
		t.Fatalf("Schema() did not return an independent clone")
	}

	meta, err := core.ResolveCallMetadata(ctx, et, core.Call{
		ToolName: tools.ToolNameEdit,
		Input:    json.RawMessage(`{"path":"./pkg/app.go","old_text":"a","new_text":"b"}`),
	})
	if err != nil {
		t.Fatalf("ResolveCallMetadata error = %v", err)
	}
	if meta.ResolvedTarget != "workspace:pkg/app.go" || meta.SideEffect != core.SideEffectMutating {
		t.Fatalf("meta = %+v, want workspace:pkg/app.go mutating", meta)
	}

	for _, uri := range []string{"https://example.com/a", "blob://act_1", "memory://global/MEMORY.md", "skill://dream/SKILL.md"} {
		in, _ := json.Marshal(map[string]any{"path": uri, "old_text": "a", "new_text": "b"})
		m, err := core.ResolveCallMetadata(ctx, et, core.Call{ToolName: tools.ToolNameEdit, Input: in})
		if !errors.Is(err, tools.ErrUnsupportedTargetKind) || m.SideEffect != core.SideEffectUnknown {
			t.Fatalf("ClassifyCall(%s) = (%+v, %v), want ErrUnsupportedTargetKind + unknown", uri, m, err)
		}
	}

	for _, raw := range []string{``, `{}`, `{"path":"../escape.go","old_text":"a","new_text":"b"}`} {
		if _, err := core.ResolveCallMetadata(ctx, et, core.Call{ToolName: tools.ToolNameEdit, Input: json.RawMessage(raw)}); !errors.Is(err, tools.ErrInvalidResourceTarget) {
			t.Fatalf("ClassifyCall(%s) err = %v, want ErrInvalidResourceTarget", raw, err)
		}
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := et.ClassifyCall(canceledCtx, core.Call{Input: json.RawMessage(`{"path":"a.go","old_text":"a","new_text":"b"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClassifyCall(canceled) err = %v, want context.Canceled", err)
	}
}

func TestEditTool_ExecuteSuccessPopulatesEditDiffRefAndMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var captured tools.EditFileRequest
	et := tools.NewEditTool(stubFileEditor{fn: func(_ context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
		captured = req
		return tools.EditFileResult{
			Path:         req.Path,
			Version:      "sha256:v2",
			Replacements: 2,
			EditDiffRef:  "diff:act_42:pkg/app.go",
			DiffSummary:  "+2 -2 lines",
			Diff:         "@@ -1,2 +1,2 @@\n-old\n+new",
		}, nil
	}})

	res, err := et.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameEdit,
		SessionID: "sess_e",
		Input:     json.RawMessage(`{"path":"pkg/app.go","old_text":"old","new_text":"new","expected_version":"sha256:v1","replace_all":true}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("edit failed: res=%+v err=%v", res, err)
	}
	if captured.SessionID != "sess_e" || captured.Path != "pkg/app.go" || captured.OldText != "old" || captured.NewText != "new" || captured.ExpectedVersion != "sha256:v1" || !captured.ReplaceAll {
		t.Fatalf("unexpected EditFileRequest: %+v", captured)
	}
	if res.EditDiffRef != "diff:act_42:pkg/app.go" {
		t.Fatalf("Result.EditDiffRef = %q, want %q", res.EditDiffRef, "diff:act_42:pkg/app.go")
	}
	if res.Metadata["edit_diff_ref"] != "diff:act_42:pkg/app.go" || res.Metadata["version"] != "sha256:v2" || res.Metadata["replacements"] != "2" || res.Metadata["diff_summary"] != "+2 -2 lines" {
		t.Fatalf("unexpected metadata: %+v", res.Metadata)
	}
	for _, want := range []string{"status: edited", "target: workspace:pkg/app.go", "version: sha256:v2", "replacements: 2", "edit_diff_ref: diff:act_42:pkg/app.go", "@@ -1,2 +1,2 @@"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q:\n%s", want, res.Output)
		}
	}

	// Deletion edit (new_text="") is valid.
	delRes, err := et.Execute(ctx, core.Call{
		ToolName: tools.ToolNameEdit,
		Input:    json.RawMessage(`{"path":"pkg/app.go","old_text":"obsolete","new_text":""}`),
	})
	if err != nil || delRes.IsError || captured.NewText != "" {
		t.Fatalf("deletion edit failed: res=%+v err=%v captured=%+v", delRes, err, captured)
	}
}

func TestEditTool_SelfCorrectingErrorsAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Unwired editor.
	unwired := tools.NewEditTool(nil)
	if r, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"a.go","old_text":"x","new_text":"y"}`)}); err != nil || !r.IsError || r.Metadata["error_code"] != "capability_unavailable" {
		t.Fatalf("unwired edit = (%+v, %v), want capability_unavailable", r, err)
	}

	// Input validation errors.
	badInputs := []struct {
		name     string
		input    string
		wantCode string
	}{
		{"non_workspace_uri", `{"path":"https://example.com","old_text":"a","new_text":"b"}`, "unsupported_target"},
		{"empty_old_text", `{"path":"a.go","old_text":"","new_text":"b"}`, "invalid_arguments"},
		{"missing_old_text", `{"path":"a.go","new_text":"b"}`, "invalid_arguments"},
		{"missing_new_text", `{"path":"a.go","old_text":"a"}`, "invalid_arguments"},
		{"noop_identical_text", `{"path":"a.go","old_text":"same","new_text":"same"}`, "invalid_arguments"},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(tc.input)})
			if err != nil || !r.IsError || r.Metadata["error_code"] != tc.wantCode {
				t.Fatalf("Execute(%s) = (%+v, %v), want error_code=%q", tc.input, r, err, tc.wantCode)
			}
		})
	}

	et := tools.NewEditTool(stubFileEditor{fn: func(_ context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
		switch req.Path {
		case "zero.go":
			return tools.EditFileResult{}, tools.ErrEditMatchNotFound
		case "multi.go":
			return tools.EditFileResult{}, &tools.AmbiguousMatchError{Path: req.Path, MatchCount: 3}
		case "multi_bare.go":
			return tools.EditFileResult{}, tools.ErrEditAmbiguousMatch
		case "conflict.go":
			return tools.EditFileResult{}, &tools.VersionConflictError{
				Path:            req.Path,
				ExpectedVersion: req.ExpectedVersion,
				CurrentVersion:  "sha256:latest",
			}
		case "missing.go":
			return tools.EditFileResult{}, fs.ErrNotExist
		case "binary.png":
			return tools.EditFileResult{}, tools.ErrBinaryFile
		case "unavail.go":
			return tools.EditFileResult{}, fmt.Errorf("%w: workspace read-only", tools.ErrCapabilityUnavailable)
		case "io.go":
			return tools.EditFileResult{}, errors.New("permission denied")
		case "cancel.go":
			return tools.EditFileResult{}, context.Canceled
		default:
			return tools.EditFileResult{}, errors.New("unexpected")
		}
	}})

	cases := []struct {
		path        string
		wantCode    string
		wantHint    string
		wantMetaKey string
		wantMetaVal string
	}{
		{"zero.go", "match_not_found", "call read", "", ""},
		{"multi.go", "ambiguous_match", "replace_all=true", "match_count", "3"},
		{"multi_bare.go", "ambiguous_match", "replace_all=true", "", ""},
		{"conflict.go", "version_conflict", "Call read", "current_version", "sha256:latest"},
		{"missing.go", "not_found", "use write", "", ""},
		{"binary.png", "binary_file", "binary file", "", ""},
		{"unavail.go", "capability_unavailable", "unavailable", "", ""},
		{"io.go", "edit_failed", "permission denied", "", ""},
	}
	for _, tc := range cases {
		t.Run("err_"+tc.path, func(t *testing.T) {
			t.Parallel()
			in, _ := json.Marshal(map[string]any{
				"path":             tc.path,
				"old_text":         "a",
				"new_text":         "b",
				"expected_version": "sha256:stale",
			})
			r, err := et.Execute(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: in})
			if err != nil {
				t.Fatalf("expected tool error result, got Go error: %v", err)
			}
			if !r.IsError || r.Metadata["error_code"] != tc.wantCode {
				t.Fatalf("result = %+v, want error_code=%q", r, tc.wantCode)
			}
			if !strings.Contains(r.Output, tc.wantHint) {
				t.Errorf("output missing hint %q:\n%s", tc.wantHint, r.Output)
			}
			if tc.wantMetaKey != "" && r.Metadata[tc.wantMetaKey] != tc.wantMetaVal {
				t.Errorf("Metadata[%q] = %q, want %q", tc.wantMetaKey, r.Metadata[tc.wantMetaKey], tc.wantMetaVal)
			}
		})
	}

	if _, err := et.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"cancel.go","old_text":"a","new_text":"b"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled edit err = %v, want context.Canceled", err)
	}
}
