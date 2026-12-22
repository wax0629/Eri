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

type stubKnowledgeEditor struct {
	fn func(ctx context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error)
}

func (s stubKnowledgeEditor) EditKnowledge(ctx context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
	return s.fn(ctx, req)
}

func TestEditTool_ClassifyCallAndNonWorkspaceRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	et := tools.NewEditTool(nil)
	schema := et.Schema()
	if strings.Contains(string(schema), "skill://") || strings.Contains(et.Description(), "skill://") {
		t.Fatalf("edit schema/description must not mention skill://")
	}
	if !strings.Contains(string(schema), "memory://") || !strings.Contains(et.Description(), "memory://") {
		t.Fatalf("edit schema/description must mention memory://")
	}
	schema[0] = 'X'
	if bytes.Equal(et.Schema(), schema) {
		t.Fatalf("Schema() did not return an independent clone")
	}

	for _, tc := range []struct {
		input      string
		wantTarget string
	}{
		{`{"path":"./pkg/app.go","old_text":"a","new_text":"b"}`, "workspace:pkg/app.go"},
		{`{"path":"workspace:pkg/app.go","old_text":"a","new_text":"b"}`, "workspace:pkg/app.go"},
		{`{"path":"memory://global/MEMORY.md","old_text":"a","new_text":"b"}`, "memory:global/MEMORY.md"},
		{`{"path":"memory://project/decisions.md","old_text":"a","new_text":"b"}`, "memory:project/decisions.md"},
		{`{"path":"memory:global/MEMORY.md","old_text":"a","new_text":"b"}`, "memory:global/MEMORY.md"},
	} {
		meta, err := core.ResolveCallMetadata(ctx, et, core.Call{ToolName: tools.ToolNameEdit, Input: json.RawMessage(tc.input)})
		if err != nil {
			t.Fatalf("ResolveCallMetadata(%s) error = %v", tc.input, err)
		}
		if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != core.SideEffectMutating {
			t.Fatalf("meta = %+v, want %q mutating", meta, tc.wantTarget)
		}
	}

	for _, uri := range []string{
		"https://example.com/a",
		"web:https://example.com/a",
		"blob://act_1",
		"blob:act_1",
	} {
		in, _ := json.Marshal(map[string]any{"path": uri, "old_text": "a", "new_text": "b"})
		dm, derr := et.ClassifyCall(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: in})
		if !errors.Is(derr, tools.ErrUnsupportedTargetKind) || dm.SideEffect != core.SideEffectUnknown {
			t.Fatalf("direct ClassifyCall(%s) = (%+v, %v), want ErrUnsupportedTargetKind + unknown", uri, dm, derr)
		}
		m, err := core.ResolveCallMetadata(ctx, et, core.Call{ToolName: tools.ToolNameEdit, Input: in})
		if !errors.Is(err, tools.ErrUnsupportedTargetKind) || m.SideEffect != core.SideEffectUnknown {
			t.Fatalf("ResolveCallMetadata(%s) = (%+v, %v), want ErrUnsupportedTargetKind + unknown", uri, m, err)
		}
	}

	for _, raw := range []string{
		``,
		`{}`,
		`{"path":"file:relative.go","old_text":"a","new_text":"b"}`,
		`{"path":"c:drive-relative.go","old_text":"a","new_text":"b"}`,
		`{"path":"skill://dream/SKILL.md","old_text":"a","new_text":"b"}`,
		`{"path":"skill:dream/SKILL.md","old_text":"a","new_text":"b"}`,
		`{"path":"memory://../escape.md","old_text":"a","new_text":"b"}`,
		`{"path":"memory://project/../global/n.md","old_text":"a","new_text":"b"}`,
		`{"path":"memory://global//abs.md","old_text":"a","new_text":"b"}`,
		`{"path":"a.go","old_text":"a","new_text":"b","expected_version":"   "}`,
		`{"path":"workspace:workspace:a.go","old_text":"a","new_text":"b"}`,
		`{"path":"a.go","old_text":"a","new_text":"b","replaceAll":true}`,
		`{"path":"a.go","old_text":"a","new_text":"b","expectedVersion":"v1"}`,
	} {
		m, err := et.ClassifyCall(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: json.RawMessage(raw)})
		if !errors.Is(err, tools.ErrInvalidResourceTarget) || m.SideEffect != core.SideEffectUnknown {
			t.Fatalf("ClassifyCall(%s) = (%+v, %v), want ErrInvalidResourceTarget + unknown", raw, m, err)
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

	// Table-driven ReplaceAll forwarding: true, explicit false, and omitted default (false).
	for _, tc := range []struct {
		name           string
		input          string
		wantReplaceAll bool
		wantNewText    string
	}{
		{"explicit_true", `{"path":"pkg/app.go","old_text":"old","new_text":"new","replace_all":true}`, true, "new"},
		{"explicit_false", `{"path":"pkg/app.go","old_text":"old","new_text":"new","replace_all":false}`, false, "new"},
		{"omitted_defaults_false_and_delete", `{"path":"pkg/app.go","old_text":"obsolete","new_text":""}`, false, ""},
	} {
		r, err := et.Execute(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: json.RawMessage(tc.input)})
		if err != nil || r.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", tc.name, r, err)
		}
		if captured.ReplaceAll != tc.wantReplaceAll || captured.NewText != tc.wantNewText {
			t.Fatalf("%s captured=%+v, want ReplaceAll=%v NewText=%q", tc.name, captured, tc.wantReplaceAll, tc.wantNewText)
		}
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

	// Unknown guard fields must be rejected with zero calls to FileEditor.
	editBackendCalls := 0
	guardedET := tools.NewEditTool(stubFileEditor{fn: func(_ context.Context, _ tools.EditFileRequest) (tools.EditFileResult, error) {
		editBackendCalls++
		return tools.EditFileResult{}, nil
	}})
	for _, tc := range []struct {
		input    string
		wantHint string
	}{
		{`{"path":"src/main.go","old_text":"a","new_text":"b","replaceAll":true}`, "replaceAll"},
		{`{"path":"src/main.go","old_text":"a","new_text":"b","expectedVersion":"v1"}`, "expectedVersion"},
		{`{"path":"src/main.go","old_text":"a","new_text":"b","expected_version":"   "}`, "whitespace-only"},
		{`{"path":"src/main.go","old_text":"a","new_text":"b"}{"extra":1}`, "single JSON object"},
	} {
		r, err := guardedET.Execute(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: json.RawMessage(tc.input)})
		if err != nil || !r.IsError || r.Metadata["error_code"] != "invalid_arguments" || !strings.Contains(r.Output, tc.wantHint) {
			t.Fatalf("unknown field (%s) = (%+v, %v), want invalid_arguments containing %q", tc.input, r, err, tc.wantHint)
		}
	}
	if editBackendCalls != 0 {
		t.Fatalf("unknown fields must never reach FileEditor, got %d calls", editBackendCalls)
	}

	et := tools.NewEditTool(stubFileEditor{fn: func(_ context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
		switch req.Path {
		case "zero.go", " leading.txt":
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
		case "sub_timeout.go":
			return tools.EditFileResult{}, fmt.Errorf("edit backend timed out: %w", context.DeadlineExceeded)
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
		{"./ leading.txt", "match_not_found", `"./ leading.txt"`, "", ""},
		{"multi.go", "ambiguous_match", "replace_all=true", "match_count", "3"},
		{"multi_bare.go", "ambiguous_match", "replace_all=true", "", ""},
		{"conflict.go", "version_conflict", "Call read", "current_version", "sha256:latest"},
		{"missing.go", "not_found", "use write", "", ""},
		{"binary.png", "binary_file", "binary file", "", ""},
		{"unavail.go", "capability_unavailable", "unavailable", "", ""},
		{"io.go", "edit_failed", "permission denied", "", ""},
		{"sub_timeout.go", "edit_failed", "timed out", "", ""},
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

	// Caller context cancellation propagates as Go error.
	execCtx, cancel := context.WithCancel(ctx)
	cancelET := tools.NewEditTool(stubFileEditor{fn: func(c context.Context, _ tools.EditFileRequest) (tools.EditFileResult, error) {
		cancel()
		return tools.EditFileResult{}, c.Err()
	}})
	if _, err := cancelET.Execute(execCtx, core.Call{Input: json.RawMessage(`{"path":"a.go","old_text":"a","new_text":"b"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled edit err = %v, want context.Canceled", err)
	}
}

func TestEditTool_MemoryRoutingAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("backward_compatible_constructor_degrades_memory", func(t *testing.T) {
		t.Parallel()
		fileCalls := 0
		et := tools.NewEditTool(stubFileEditor{fn: func(_ context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
			fileCalls++
			return tools.EditFileResult{Path: req.Path, Version: "sha256:f2", Replacements: 1}, nil
		}})
		res, err := et.Execute(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: json.RawMessage(`{"path":"memory://global/MEMORY.md","old_text":"a","new_text":"b"}`)})
		if err != nil || !res.IsError || res.Metadata["error_code"] != "capability_unavailable" || res.Metadata["resource_kind"] != string(tools.ResourceKindMemory) {
			t.Fatalf("unwired memory edit = (%+v, %v), want capability_unavailable", res, err)
		}
		if fileCalls != 0 {
			t.Fatalf("memory edit must not invoke FileEditor, got %d calls", fileCalls)
		}
	})

	t.Run("routes_memory_and_rejects_skill", func(t *testing.T) {
		t.Parallel()
		var captured tools.EditKnowledgeRequest
		backendCalls := 0
		et := tools.NewEditToolWithDeps(tools.EditDeps{
			Knowledge: stubKnowledgeEditor{fn: func(_ context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
				backendCalls++
				captured = req
				return tools.EditKnowledgeResult{
					Path:         req.Path,
					Version:      "sha256:m3",
					Replacements: 1,
					EditDiffRef:  "diff:mem:2",
					DiffSummary:  "+1/-1 lines",
					Diff:         "-old\n+new",
				}, nil
			}},
		})

		unwiredFile, err := et.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"local.txt","old_text":"a","new_text":"b"}`)})
		if err != nil || !unwiredFile.IsError || unwiredFile.Metadata["error_code"] != "capability_unavailable" {
			t.Fatalf("unwired file edit = (%+v, %v), want capability_unavailable", unwiredFile, err)
		}

		for _, tc := range []struct {
			input    string
			wantHint string
		}{
			{`{"path":"skill://dream/SKILL.md","old_text":"a","new_text":"b"}`, "unsupported URI scheme"},
			{`{"path":"memory://project/../global/n.md","old_text":"a","new_text":"b"}`, ".."},
			{`{"path":"memory://global//abs.md","old_text":"a","new_text":"b"}`, "empty path segments"},
			{`{"path":"memory://global/MEMORY.md","old_text":"a","new_text":"b","expected_version":"   "}`, "whitespace-only"},
			{`{"path":"memory://global/MEMORY.md","old_text":"a","new_text":"b","replace_all":true}`, `"memory://global/MEMORY.md"`},
		} {
			badRes, err := et.Execute(ctx, core.Call{Input: json.RawMessage(tc.input)})
			if err != nil || !badRes.IsError || badRes.Metadata["error_code"] != "invalid_arguments" || !strings.Contains(badRes.Output, tc.wantHint) {
				t.Fatalf("Execute(%s) = (%+v, %v), want invalid_arguments containing %q", tc.input, badRes, err, tc.wantHint)
			}
		}
		if backendCalls != 0 {
			t.Fatalf("invalid memory edit inputs must never invoke backend, got %d calls", backendCalls)
		}

		res, err := et.Execute(ctx, core.Call{
			ToolName:  tools.ToolNameEdit,
			SessionID: "sess_me",
			Input:     json.RawMessage(`{"path":"memory://global/MEMORY.md","old_text":"old","new_text":"new","expected_version":"  sha256:m2  ","replace_all":true}`),
		})
		if err != nil || res.IsError {
			t.Fatalf("memory edit failed: res=%+v err=%v", res, err)
		}
		if captured.SessionID != "sess_me" || captured.Path != "global/MEMORY.md" || captured.OldText != "old" || captured.NewText != "new" || captured.ExpectedVersion != "sha256:m2" || !captured.ReplaceAll {
			t.Fatalf("unexpected EditKnowledgeRequest: %+v", captured)
		}
		if res.EditDiffRef != "diff:mem:2" || res.Metadata["resource_kind"] != string(tools.ResourceKindMemory) || res.Metadata["target"] != "memory:global/MEMORY.md" || res.Metadata["version"] != "sha256:m3" {
			t.Fatalf("unexpected memory edit result: %+v", res)
		}
	})

	t.Run("error_mappings_and_secret_redaction", func(t *testing.T) {
		t.Parallel()
		const leakedSecret = "ghp_SUPERSECRETTOKEN12345"
		et := tools.NewEditToolWithDeps(tools.EditDeps{
			Knowledge: stubKnowledgeEditor{fn: func(_ context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
				switch req.Path {
				case "global/miss.md":
					return tools.EditKnowledgeResult{}, tools.ErrEditMatchNotFound
				case "global/ambig.md":
					return tools.EditKnowledgeResult{}, &tools.AmbiguousMatchError{Path: req.Path, MatchCount: 2}
				case "global/vc.md":
					return tools.EditKnowledgeResult{}, &tools.VersionConflictError{Path: req.Path, ExpectedVersion: req.ExpectedVersion, CurrentVersion: "sha256:latest"}
				case "global/vc_missing.md":
					return tools.EditKnowledgeResult{}, &tools.VersionConflictError{Path: req.Path, ExpectedVersion: req.ExpectedVersion, Missing: true}
				case "global/vc_empty_expected.md":
					return tools.EditKnowledgeResult{}, &tools.VersionConflictError{Path: req.Path, CurrentVersion: "sha256:latest"}
				case "global/ambig_nil.md":
					return tools.EditKnowledgeResult{}, (*tools.AmbiguousMatchError)(nil)
				case "global/secret_nil.md":
					return tools.EditKnowledgeResult{}, (*tools.SecretDetectedError)(nil)
				case "global/notfound.md":
					return tools.EditKnowledgeResult{}, tools.ErrNotFound
				case "project/unbound.md":
					return tools.EditKnowledgeResult{}, fmt.Errorf("%w: session has no project", tools.ErrInvalidResourceTarget)
				case "global/secret_rule.md":
					return tools.EditKnowledgeResult{}, &tools.SecretDetectedError{Path: req.Path, Rule: "private_key"}
				case "global/secret_raw.md", "global/" + leakedSecret + ".md":
					return tools.EditKnowledgeResult{}, fmt.Errorf("%w: token %s", tools.ErrSecretDetected, leakedSecret)
				case "global/unavail.md":
					return tools.EditKnowledgeResult{}, fmt.Errorf("%w: store disabled", tools.ErrCapabilityUnavailable)
				case "global/sub_timeout.md":
					return tools.EditKnowledgeResult{}, fmt.Errorf("lock wait: %w", context.DeadlineExceeded)
				default:
					return tools.EditKnowledgeResult{}, errors.New("io error")
				}
			}},
		})

		cases := []struct {
			name        string
			path        string
			expectedVer string
			wantCode    string
			wantHint    string
			forbidHint  string
			wantMetaKey string
			wantMetaVal string
		}{
			{"match_not_found", "memory://global/miss.md", "sha256:stale", "match_not_found", `"memory://global/miss.md"`, "", "", ""},
			{"ambiguous_match", "memory://global/ambig.md", "sha256:stale", "ambiguous_match", "pass expected_version with replace_all=true", "", "match_count", "2"},
			{"ambiguous_match_typed_nil", "memory://global/ambig_nil.md", "sha256:stale", "ambiguous_match", "pass expected_version with replace_all=true", "", "", ""},
			{"version_conflict", "memory://global/vc.md", "sha256:stale", "version_conflict", `"memory://global/vc.md"`, "", "current_version", "sha256:latest"},
			{"version_conflict_deleted_points_to_write", "memory://global/vc_missing.md", "sha256:stale", "version_conflict", "use write without expected_version", "omit expected_version (or set create_only=true)", "file_missing", "true"},
			{"version_conflict_empty_expected_not_write_rule", "memory://global/vc_empty_expected.md", "", "version_conflict", "was modified since your last read", "requires expected_version", "current_version", "sha256:latest"},
			{"not_found", "memory://global/notfound.md", "sha256:stale", "not_found", "may have been deleted", "", "", ""},
			{"invalid_target_from_backend", "memory://project/unbound.md", "sha256:stale", "invalid_arguments", "no project", "", "", ""},
			{"secret_with_rule", "memory://global/secret_rule.md", "sha256:stale", "secret_detected", "private_key", "", "rule", "private_key"},
			{"secret_never_leaks_plaintext", "memory://global/secret_raw.md", "sha256:stale", "secret_detected", "redacted reference", "", "", ""},
			{"secret_never_leaks_target_path", "memory://global/" + leakedSecret + ".md", "sha256:stale", "secret_detected", "redacted reference", "", "", ""},
			{"secret_typed_nil", "memory://global/secret_nil.md", "sha256:stale", "secret_detected", "redacted reference", "", "", ""},
			{"capability_unavailable", "memory://global/unavail.md", "sha256:stale", "capability_unavailable", "memory editor", "", "", ""},
			{"backend_sub_timeout", "memory://global/sub_timeout.md", "sha256:stale", "edit_failed", "deadline exceeded", "", "", ""},
			{"generic_error", "memory://global/other.md", "sha256:stale", "edit_failed", "io error", "", "", ""},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				payload := map[string]any{
					"path":     tc.path,
					"old_text": "a",
					"new_text": "b",
				}
				if tc.expectedVer != "" {
					payload["expected_version"] = tc.expectedVer
				}
				in, _ := json.Marshal(payload)
				r, err := et.Execute(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: in})
				if err != nil {
					t.Fatalf("unexpected Go error: %v", err)
				}
				if !r.IsError || r.Metadata["error_code"] != tc.wantCode || r.Metadata["resource_kind"] != string(tools.ResourceKindMemory) {
					t.Fatalf("got %+v, want error_code=%q resource_kind=memory", r, tc.wantCode)
				}
				if !strings.Contains(r.Output, tc.wantHint) {
					t.Errorf("output missing %q:\n%s", tc.wantHint, r.Output)
				}
				if tc.forbidHint != "" && strings.Contains(r.Output, tc.forbidHint) {
					t.Errorf("output must not contain %q:\n%s", tc.forbidHint, r.Output)
				}
				if strings.Contains(r.Output, leakedSecret) {
					t.Fatalf("output leaked plaintext secret: %s", r.Output)
				}
				for k, v := range r.Metadata {
					if strings.Contains(v, leakedSecret) {
						t.Fatalf("Metadata[%q] leaked plaintext secret: %q", k, v)
					}
				}
				if tc.wantCode == "secret_detected" && r.Metadata["target"] != "" {
					t.Fatalf("secret_detected must omit target metadata, got %q", r.Metadata["target"])
				}
				if tc.wantMetaKey != "" && r.Metadata[tc.wantMetaKey] != tc.wantMetaVal {
					t.Errorf("Metadata[%q] = %q, want %q", tc.wantMetaKey, r.Metadata[tc.wantMetaKey], tc.wantMetaVal)
				}
			})
		}
	})

	t.Run("caller_cancel_propagates", func(t *testing.T) {
		t.Parallel()
		execCtx, cancel := context.WithCancel(ctx)
		et := tools.NewEditToolWithDeps(tools.EditDeps{
			Knowledge: stubKnowledgeEditor{fn: func(c context.Context, _ tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
				cancel()
				return tools.EditKnowledgeResult{}, c.Err()
			}},
		})
		if _, err := et.Execute(execCtx, core.Call{Input: json.RawMessage(`{"path":"memory://global/MEMORY.md","old_text":"a","new_text":"b"}`)}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled memory edit err = %v, want context.Canceled", err)
		}
	})
}
