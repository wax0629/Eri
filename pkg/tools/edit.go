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

	"github.com/wax0629/eri/pkg/core"
)

const (
	// ToolNameEdit is the canonical tool name for the standard edit tool.
	ToolNameEdit = "edit"
)

var editToolSchema = []byte(`{"type":"object","properties":{"path":{"type":"string","description":"Path or URI of the existing resource to edit: local file path (relative to the session working directory, absolute, or ~/ path) or memory://global/<rel> / memory://project/<rel>."},"old_text":{"type":"string","description":"Exact existing text to find and replace (must be non-empty)."},"new_text":{"type":"string","description":"Replacement text (may be empty to delete old_text)."},"expected_version":{"type":"string","description":"Optional version fingerprint from a prior read (required when replace_all=true on a memory:// resource); fails with a conflict error if the resource changed."},"replace_all":{"type":"boolean","description":"When true, replace every occurrence of old_text (requires expected_version on memory:// resources); when false, old_text must match exactly once."}},"required":["path","old_text","new_text"],"additionalProperties":false}`)

// EditDeps wires optional narrow resource editors into EditTool.
type EditDeps struct {
	Files     FileEditor
	Knowledge KnowledgeEditor
}

// EditTool implements the model-visible standard "edit" tool (core.Tool + core.CallClassifier).
// It is stateless and safe for concurrent calls; path-level serialization is enforced by the backend editor.
type EditTool struct {
	deps EditDeps
}

// NewEditTool constructs a standard edit tool backed by a workspace FileEditor.
func NewEditTool(files FileEditor) *EditTool {
	return NewEditToolWithDeps(EditDeps{Files: files})
}

// NewEditToolWithDeps constructs a standard edit tool backed by deps.
func NewEditToolWithDeps(deps EditDeps) *EditTool {
	return &EditTool{deps: deps}
}

// Name returns "edit".
func (t *EditTool) Name() string { return ToolNameEdit }

// Description returns the model-facing description of the edit tool.
func (t *EditTool) Description() string {
	return "Perform an exact text replacement on an existing local file (relative to the session working directory, absolute, or ~ path) or Markdown memory resource (memory://global/<rel> or memory://project/<rel>). Pass expected_version from a prior read to guard against concurrent edits, and include enough context in old_text for a unique match unless replace_all=true."
}

// Schema returns a cloned copy of the edit tool's JSON Schema.
func (t *EditTool) Schema() json.RawMessage { return bytes.Clone(editToolSchema) }

// SideEffect returns core.SideEffectMutating.
func (t *EditTool) SideEffect() core.SideEffect { return core.SideEffectMutating }

type editInput struct {
	Path            string  `json:"path"`
	OldText         *string `json:"old_text"`
	NewText         *string `json:"new_text"`
	ExpectedVersion string  `json:"expected_version,omitempty"`
	ReplaceAll      bool    `json:"replace_all,omitempty"`
}

func parseEditTarget(raw json.RawMessage) (editInput, ResourceTarget, error) {
	var in editInput
	if err := decodeJSONObject(raw, &in); err != nil {
		return editInput{}, ResourceTarget{}, err
	}
	if in.Path == "" {
		return editInput{}, ResourceTarget{}, fmt.Errorf("%w: path is required", ErrInvalidResourceTarget)
	}
	target, err := ParseResourceTarget(in.Path)
	if err != nil {
		return editInput{}, ResourceTarget{}, err
	}
	if target.Kind != ResourceKindWorkspaceFile && target.Kind != ResourceKindMemory {
		return editInput{}, target, fmt.Errorf("%w: edit only supports workspace files and memory:// resources, got %s (%s)", ErrUnsupportedTargetKind, target.Kind, target.ResolvedTarget)
	}
	if in.ExpectedVersion != "" {
		trimmed := strings.TrimSpace(in.ExpectedVersion)
		if trimmed == "" {
			return editInput{}, target, fmt.Errorf("%w: expected_version must not be whitespace-only", ErrInvalidResourceTarget)
		}
		in.ExpectedVersion = trimmed
	}
	return in, target, nil
}

// ClassifyCall validates local file or memory:// targets and rejects unsupported URIs (http(s)://, blob://).
func (t *EditTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	_, target, err := parseEditTarget(call.Input)
	if err != nil {
		return core.CallMetadata{
			ResolvedTarget: target.ResolvedTarget,
			SideEffect:     core.SideEffectUnknown,
		}, err
	}
	return core.CallMetadata{
		ResolvedTarget: target.ResolvedTarget,
		SideEffect:     core.SideEffectMutating,
	}, nil
}

// Execute applies an exact edit on a workspace file or memory:// resource, populates EditDiffRef and Metadata,
// and converts match, conflict, and secret-detection failures into self-correctable errors.
func (t *EditTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.Result{}, err
	}
	in, target, err := parseEditTarget(call.Input)
	if err != nil {
		code := "invalid_arguments"
		if errors.Is(err, ErrUnsupportedTargetKind) {
			code = "unsupported_target"
		}
		return errorResult(code, target.ResolvedTarget, fmt.Sprintf("invalid edit arguments: %v", err)), nil
	}
	if in.OldText == nil || *in.OldText == "" {
		return errorResult("invalid_arguments", target.ResolvedTarget, "invalid edit arguments: old_text must be a non-empty string (use write to create or overwrite a whole file)"), nil
	}
	if in.NewText == nil {
		return errorResult("invalid_arguments", target.ResolvedTarget, "invalid edit arguments: new_text is required (pass an empty string \"\" to delete old_text)"), nil
	}
	if *in.OldText == *in.NewText {
		return errorResult("invalid_arguments", target.ResolvedTarget, "invalid edit arguments: old_text and new_text are identical; no change requested"), nil
	}
	if target.Kind == ResourceKindMemory && in.ReplaceAll && in.ExpectedVersion == "" {
		msg := fmt.Sprintf("invalid edit arguments: replace_all=true on %s requires expected_version; call read on %q first to obtain the latest version fingerprint", target.ResolvedTarget, formatRetryTarget(target))
		return errorResult("invalid_arguments", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
	}

	switch target.Kind {
	case ResourceKindWorkspaceFile:
		return t.execWorkspaceEdit(ctx, call, in, target)
	case ResourceKindMemory:
		return t.execKnowledgeEdit(ctx, call, in, target)
	default:
		return errorResult("unsupported_target", target.ResolvedTarget, fmt.Sprintf("unsupported edit resource kind %q", target.Kind)), nil
	}
}

func (t *EditTool) execWorkspaceEdit(ctx context.Context, call core.Call, in editInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Files == nil {
		return errorResult(
			"capability_unavailable",
			target.ResolvedTarget,
			fmt.Sprintf("workspace file editor is not configured in this runtime; cannot edit %s", target.ResolvedTarget),
			"resource_kind", string(target.Kind),
		), nil
	}
	res, err := t.deps.Files.EditFile(ctx, EditFileRequest{
		SessionID:       call.SessionID,
		Path:            target.Locator,
		OldText:         *in.OldText,
		NewText:         *in.NewText,
		ExpectedVersion: in.ExpectedVersion,
		ReplaceAll:      in.ReplaceAll,
	})
	if err != nil {
		return handleEditError(ctx, target, in.ExpectedVersion, err)
	}
	return formatEditResult(target, res), nil
}

func (t *EditTool) execKnowledgeEdit(ctx context.Context, call core.Call, in editInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Knowledge == nil {
		return errorResult(
			"capability_unavailable",
			target.ResolvedTarget,
			fmt.Sprintf("memory editor is not configured in this runtime; cannot edit %s", target.ResolvedTarget),
			"resource_kind", string(target.Kind),
		), nil
	}
	res, err := t.deps.Knowledge.EditKnowledge(ctx, EditKnowledgeRequest{
		SessionID:       call.SessionID,
		Path:            target.Locator,
		OldText:         *in.OldText,
		NewText:         *in.NewText,
		ExpectedVersion: in.ExpectedVersion,
		ReplaceAll:      in.ReplaceAll,
	})
	if err != nil {
		return handleEditError(ctx, target, in.ExpectedVersion, err)
	}
	return formatEditResult(target, EditFileResult(res)), nil
}

func formatEditResult(target ResourceTarget, res EditFileResult) core.Result {
	displayPath := cmp.Or(res.Path, target.Locator)
	meta := map[string]string{
		"resource_kind": string(target.Kind),
		"target":        target.ResolvedTarget,
		"path":          displayPath,
	}
	if res.Version != "" {
		meta["version"] = res.Version
	}
	if res.Replacements > 0 {
		meta["replacements"] = strconv.Itoa(res.Replacements)
	}
	if res.EditDiffRef != "" {
		meta["edit_diff_ref"] = res.EditDiffRef
	}
	if res.DiffSummary != "" {
		meta["diff_summary"] = res.DiffSummary
	}

	var b strings.Builder
	b.WriteString("status: edited\n")
	fmt.Fprintf(&b, "target: %s", target.ResolvedTarget)
	if res.Version != "" {
		fmt.Fprintf(&b, "\nversion: %s", res.Version)
	}
	if res.Replacements > 0 {
		fmt.Fprintf(&b, "\nreplacements: %d", res.Replacements)
	}
	if res.EditDiffRef != "" {
		fmt.Fprintf(&b, "\nedit_diff_ref: %s", res.EditDiffRef)
	}
	if res.DiffSummary != "" {
		fmt.Fprintf(&b, "\ndiff_summary: %s", res.DiffSummary)
	}
	if res.Diff != "" {
		b.WriteString("\n---\n")
		b.WriteString(res.Diff)
	}

	return core.Result{
		Output:      b.String(),
		EditDiffRef: res.EditDiffRef,
		Metadata:    meta,
	}
}

func handleEditError(ctx context.Context, target ResourceTarget, reqExpectedVersion string, err error) (core.Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return core.Result{}, ctxErr
	}
	switch {
	case errors.Is(err, ErrSecretDetected):
		return secretDetectedResult("edit", target, err), nil
	case errors.Is(err, ErrVersionConflict):
		return versionConflictResult("edit", target, reqExpectedVersion, err), nil
	case errors.Is(err, ErrEditMatchNotFound):
		msg := fmt.Sprintf("old_text was not found in %s; call read on %q to inspect the exact current text, indentation, and line endings before retrying edit", target.ResolvedTarget, formatRetryTarget(target))
		return errorResult("match_not_found", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrEditAmbiguousMatch):
		matchCount := ""
		countHint := ""
		var ambErr *AmbiguousMatchError
		if errors.As(err, &ambErr) && ambErr != nil && ambErr.MatchCount > 0 {
			matchCount = strconv.Itoa(ambErr.MatchCount)
			countHint = fmt.Sprintf(" (%d matches)", ambErr.MatchCount)
		}
		msg := fmt.Sprintf("old_text matched multiple locations%s in %s; include more surrounding context in old_text for a unique match, or set replace_all=true to replace all occurrences", countHint, target.ResolvedTarget)
		if target.Kind == ResourceKindMemory {
			msg = fmt.Sprintf("old_text matched multiple locations%s in %s; call read on %q to inspect the latest content, then either include more surrounding context in old_text for a unique match or pass expected_version with replace_all=true", countHint, target.ResolvedTarget, formatRetryTarget(target))
		}
		return errorResult("ambiguous_match", target.ResolvedTarget, msg, "resource_kind", string(target.Kind), "match_count", matchCount), nil
	case errors.Is(err, ErrNotFound), errors.Is(err, fs.ErrNotExist):
		msg := fmt.Sprintf("cannot edit %s because the file does not exist; use write to create a new file", target.ResolvedTarget)
		if target.Kind == ResourceKindMemory {
			msg = fmt.Sprintf("cannot edit %s because the memory resource does not exist (it may have been deleted); verify whether it should be recreated before using write", target.ResolvedTarget)
		}
		return errorResult("not_found", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrBinaryFile):
		msg := fmt.Sprintf("cannot edit %s because it is a binary file", target.ResolvedTarget)
		return errorResult("binary_file", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrInvalidResourceTarget):
		return errorResult("invalid_arguments", target.ResolvedTarget, fmt.Sprintf("invalid edit target %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrCapabilityUnavailable):
		editorLabel := "workspace file editor"
		if target.Kind == ResourceKindMemory {
			editorLabel = "memory editor"
		}
		return errorResult("capability_unavailable", target.ResolvedTarget, fmt.Sprintf("%s is unavailable for %s: %v", editorLabel, target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	default:
		return errorResult("edit_failed", target.ResolvedTarget, fmt.Sprintf("failed to edit %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	}
}
