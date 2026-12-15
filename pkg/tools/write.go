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
	// ToolNameWrite is the canonical tool name for the standard write tool.
	ToolNameWrite = "write"
)

var writeToolSchema = []byte(`{"type":"object","properties":{"path":{"type":"string","description":"File path to create or overwrite: relative to the session working directory, absolute, or ~/ path."},"content":{"type":"string","description":"Full text content to write to the file."},"expected_version":{"type":"string","description":"Optional version fingerprint from a prior read; fails with a conflict error instead of overwriting if the file changed."},"create_only":{"type":"boolean","description":"When true, fail if the file already exists instead of overwriting it."}},"required":["path","content"],"additionalProperties":false}`)

// WriteTool implements the model-visible standard "write" tool (core.Tool + core.CallClassifier).
// It is stateless and safe for concurrent calls; path-level serialization is enforced by the backend FileWriter.
type WriteTool struct {
	files FileWriter
}

// NewWriteTool constructs a standard write tool backed by files.
func NewWriteTool(files FileWriter) *WriteTool {
	return &WriteTool{files: files}
}

// Name returns "write".
func (t *WriteTool) Name() string { return ToolNameWrite }

// Description returns the model-facing description of the write tool.
func (t *WriteTool) Description() string {
	return "Create or atomically overwrite a local file (relative to the session working directory, absolute, or ~ path; missing parent directories are created). Pass expected_version from a prior read to prevent clobbering concurrent changes, or create_only=true to require creating a new file."
}

// Schema returns a cloned copy of the write tool's JSON Schema.
func (t *WriteTool) Schema() json.RawMessage { return bytes.Clone(writeToolSchema) }

// SideEffect returns core.SideEffectMutating.
func (t *WriteTool) SideEffect() core.SideEffect { return core.SideEffectMutating }

type writeInput struct {
	Path            string  `json:"path"`
	Content         *string `json:"content"`
	ExpectedVersion string  `json:"expected_version,omitempty"`
	CreateOnly      bool    `json:"create_only,omitempty"`
}

func parseWriteTarget(raw json.RawMessage) (writeInput, ResourceTarget, error) {
	var in writeInput
	if err := decodeJSONObject(raw, &in); err != nil {
		return writeInput{}, ResourceTarget{}, err
	}
	if in.Path == "" {
		return writeInput{}, ResourceTarget{}, fmt.Errorf("%w: path is required", ErrInvalidResourceTarget)
	}
	target, err := ParseResourceTarget(in.Path)
	if err != nil {
		return writeInput{}, ResourceTarget{}, err
	}
	if target.Kind != ResourceKindWorkspaceFile {
		return writeInput{}, target, fmt.Errorf("%w: write only supports workspace files, got %s (%s)", ErrUnsupportedTargetKind, target.Kind, target.ResolvedTarget)
	}
	return in, target, nil
}

// ClassifyCall validates the workspace target and rejects non-workspace URIs (http(s)://, blob://, memory://, skill://).
func (t *WriteTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	_, target, err := parseWriteTarget(call.Input)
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

// Execute writes the workspace file via FileWriter, translating optimistic version conflicts
// and create-only collisions into clear, self-correctable tool error results.
func (t *WriteTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.Result{}, err
	}
	in, target, err := parseWriteTarget(call.Input)
	if err != nil {
		code := "invalid_arguments"
		if errors.Is(err, ErrUnsupportedTargetKind) {
			code = "unsupported_target"
		}
		return errorResult(code, target.ResolvedTarget, fmt.Sprintf("invalid write arguments: %v", err)), nil
	}
	if in.Content == nil {
		return errorResult("invalid_arguments", target.ResolvedTarget, "invalid write arguments: content is required (pass an empty string \"\" to write an empty file)"), nil
	}
	if in.CreateOnly && strings.TrimSpace(in.ExpectedVersion) != "" {
		return errorResult("invalid_arguments", target.ResolvedTarget, "invalid write arguments: create_only and expected_version cannot both be set"), nil
	}
	if t.files == nil {
		return errorResult(
			"capability_unavailable",
			target.ResolvedTarget,
			fmt.Sprintf("workspace file writer is not configured in this runtime; cannot write %s", target.ResolvedTarget),
			"resource_kind", string(target.Kind),
		), nil
	}

	res, err := t.files.WriteFile(ctx, WriteFileRequest{
		SessionID:       call.SessionID,
		Path:            target.Locator,
		Content:         *in.Content,
		ExpectedVersion: in.ExpectedVersion,
		CreateOnly:      in.CreateOnly,
	})
	if err != nil {
		return handleWriteError(ctx, target, in.ExpectedVersion, err)
	}

	displayPath := cmp.Or(res.Path, target.Locator)
	status := "updated"
	if res.Created {
		status = "created"
	}
	meta := map[string]string{
		"resource_kind": string(target.Kind),
		"target":        target.ResolvedTarget,
		"path":          displayPath,
		"created":       strconv.FormatBool(res.Created),
		"bytes_written": strconv.Itoa(res.BytesWritten),
	}
	if res.Version != "" {
		meta["version"] = res.Version
	}
	if res.TotalLines > 0 {
		meta["total_lines"] = strconv.Itoa(res.TotalLines)
	}
	if res.EditDiffRef != "" {
		meta["edit_diff_ref"] = res.EditDiffRef
	}
	if res.DiffSummary != "" {
		meta["diff_summary"] = res.DiffSummary
	}

	var b strings.Builder
	fmt.Fprintf(&b, "status: %s\n", status)
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	if res.Version != "" {
		fmt.Fprintf(&b, "version: %s\n", res.Version)
	}
	fmt.Fprintf(&b, "bytes_written: %d", res.BytesWritten)
	if res.TotalLines > 0 {
		fmt.Fprintf(&b, "\nlines: %d", res.TotalLines)
	}
	if res.EditDiffRef != "" {
		fmt.Fprintf(&b, "\nedit_diff_ref: %s", res.EditDiffRef)
	}
	if res.DiffSummary != "" {
		fmt.Fprintf(&b, "\ndiff_summary: %s", res.DiffSummary)
	}

	return core.Result{
		Output:      b.String(),
		EditDiffRef: res.EditDiffRef,
		Metadata:    meta,
	}, nil
}

func handleWriteError(ctx context.Context, target ResourceTarget, reqExpectedVersion string, err error) (core.Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return core.Result{}, ctxErr
	}
	switch {
	case errors.Is(err, ErrVersionConflict):
		return versionConflictResult("write", target, reqExpectedVersion, err), nil
	case errors.Is(err, ErrAlreadyExists), errors.Is(err, fs.ErrExist):
		msg := fmt.Sprintf("cannot create %s because it already exists (create_only=true); call read on %q first and retry write with expected_version or use edit", target.ResolvedTarget, formatRetryPath(target.Locator))
		return errorResult("already_exists", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrCapabilityUnavailable):
		return errorResult("capability_unavailable", target.ResolvedTarget, fmt.Sprintf("workspace file writer is unavailable for %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	default:
		return errorResult("write_failed", target.ResolvedTarget, fmt.Sprintf("failed to write %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	}
}

func versionConflictResult(op string, target ResourceTarget, reqExpectedVersion string, err error) core.Result {
	expected := reqExpectedVersion
	current := ""
	missing := false
	var vcErr *VersionConflictError
	if errors.As(err, &vcErr) {
		expected = cmp.Or(vcErr.ExpectedVersion, expected)
		current = vcErr.CurrentVersion
		missing = vcErr.Missing
	}

	if missing {
		var b strings.Builder
		fmt.Fprintf(&b, "version conflict during %s on %s: the file no longer exists on disk and was not overwritten", op, target.ResolvedTarget)
		if expected != "" {
			fmt.Fprintf(&b, " (expected_version=%q)", expected)
		}
		fmt.Fprintf(&b, ". Verify whether %q was deleted or moved; omit expected_version (or set create_only=true) to recreate it.", formatRetryPath(target.Locator))
		return errorResult(
			"version_conflict",
			target.ResolvedTarget,
			b.String(),
			"resource_kind", string(target.Kind),
			"expected_version", expected,
			"file_missing", "true",
		)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "version conflict during %s on %s: the file was modified since your last read and was not overwritten", op, target.ResolvedTarget)
	if expected != "" || current != "" {
		fmt.Fprintf(&b, " (expected_version=%q", expected)
		if current != "" {
			fmt.Fprintf(&b, ", current_version=%q", current)
		}
		b.WriteByte(')')
	}
	fmt.Fprintf(&b, ". Call read on %q to inspect the latest content and version fingerprint, then retry %s with the updated expected_version.", formatRetryPath(target.Locator), op)

	return errorResult(
		"version_conflict",
		target.ResolvedTarget,
		b.String(),
		"resource_kind", string(target.Kind),
		"expected_version", expected,
		"current_version", current,
	)
}
