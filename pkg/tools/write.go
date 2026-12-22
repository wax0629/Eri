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

var writeToolSchema = []byte(`{"type":"object","properties":{"path":{"type":"string","description":"Resource path or URI to create or overwrite: local file path (relative to the session working directory, absolute, or ~/ path) or memory://global/<rel> / memory://project/<rel>."},"content":{"type":"string","description":"Full text content to write to the resource."},"expected_version":{"type":"string","description":"Optional version fingerprint from a prior read (required when overwriting an existing memory:// resource); fails with a conflict error instead of overwriting if the resource changed."},"create_only":{"type":"boolean","description":"When true, fail if the resource already exists instead of overwriting it."}},"required":["path","content"],"additionalProperties":false}`)

// WriteDeps wires optional narrow resource writers into WriteTool.
type WriteDeps struct {
	Files     FileWriter
	Knowledge KnowledgeWriter
}

// WriteTool implements the model-visible standard "write" tool (core.Tool + core.CallClassifier).
// It is stateless and safe for concurrent calls; path-level serialization is enforced by the backend writer.
type WriteTool struct {
	deps WriteDeps
}

// NewWriteTool constructs a standard write tool backed by a workspace FileWriter.
func NewWriteTool(files FileWriter) *WriteTool {
	return NewWriteToolWithDeps(WriteDeps{Files: files})
}

// NewWriteToolWithDeps constructs a standard write tool backed by deps.
func NewWriteToolWithDeps(deps WriteDeps) *WriteTool {
	return &WriteTool{deps: deps}
}

// Name returns "write".
func (t *WriteTool) Name() string { return ToolNameWrite }

// Description returns the model-facing description of the write tool.
func (t *WriteTool) Description() string {
	return "Create or atomically overwrite a local file (relative to the session working directory, absolute, or ~ path; missing parent directories are created) or a Markdown memory resource (memory://global/<rel> or memory://project/<rel>). Pass expected_version from a prior read to prevent clobbering concurrent changes (required when overwriting an existing memory:// resource), or create_only=true to require creating a new resource."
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
	if target.Kind != ResourceKindWorkspaceFile && target.Kind != ResourceKindMemory {
		return writeInput{}, target, fmt.Errorf("%w: write only supports workspace files and memory:// resources, got %s (%s)", ErrUnsupportedTargetKind, target.Kind, target.ResolvedTarget)
	}
	if in.ExpectedVersion != "" {
		trimmed := strings.TrimSpace(in.ExpectedVersion)
		if trimmed == "" {
			return writeInput{}, target, fmt.Errorf("%w: expected_version must not be whitespace-only", ErrInvalidResourceTarget)
		}
		in.ExpectedVersion = trimmed
	}
	return in, target, nil
}

// ClassifyCall validates local file or memory:// targets and rejects unsupported URIs (http(s)://, blob://).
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

// Execute writes a workspace file or memory:// resource via the injected writer, translating
// version conflicts, create-only collisions, and secret-detection blocks into self-correctable errors.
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
	if in.CreateOnly && in.ExpectedVersion != "" {
		return errorResult("invalid_arguments", target.ResolvedTarget, "invalid write arguments: create_only and expected_version cannot both be set"), nil
	}

	switch target.Kind {
	case ResourceKindWorkspaceFile:
		return t.execWorkspaceWrite(ctx, call, in, target)
	case ResourceKindMemory:
		return t.execKnowledgeWrite(ctx, call, in, target)
	default:
		return errorResult("unsupported_target", target.ResolvedTarget, fmt.Sprintf("unsupported write resource kind %q", target.Kind)), nil
	}
}

func (t *WriteTool) execWorkspaceWrite(ctx context.Context, call core.Call, in writeInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Files == nil {
		return errorResult(
			"capability_unavailable",
			target.ResolvedTarget,
			fmt.Sprintf("workspace file writer is not configured in this runtime; cannot write %s", target.ResolvedTarget),
			"resource_kind", string(target.Kind),
		), nil
	}
	res, err := t.deps.Files.WriteFile(ctx, WriteFileRequest{
		SessionID:       call.SessionID,
		Path:            target.Locator,
		Content:         *in.Content,
		ExpectedVersion: in.ExpectedVersion,
		CreateOnly:      in.CreateOnly,
	})
	if err != nil {
		return handleWriteError(ctx, target, in.ExpectedVersion, err)
	}
	return formatWriteResult(target, res), nil
}

func (t *WriteTool) execKnowledgeWrite(ctx context.Context, call core.Call, in writeInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Knowledge == nil {
		return errorResult(
			"capability_unavailable",
			target.ResolvedTarget,
			fmt.Sprintf("memory writer is not configured in this runtime; cannot write %s", target.ResolvedTarget),
			"resource_kind", string(target.Kind),
		), nil
	}
	res, err := t.deps.Knowledge.WriteKnowledge(ctx, WriteKnowledgeRequest{
		SessionID:       call.SessionID,
		Path:            target.Locator,
		Content:         *in.Content,
		ExpectedVersion: in.ExpectedVersion,
		CreateOnly:      in.CreateOnly,
	})
	if err != nil {
		return handleWriteError(ctx, target, in.ExpectedVersion, err)
	}
	return formatWriteResult(target, WriteFileResult(res)), nil
}

func formatWriteResult(target ResourceTarget, res WriteFileResult) core.Result {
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
	}
}

func handleWriteError(ctx context.Context, target ResourceTarget, reqExpectedVersion string, err error) (core.Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return core.Result{}, ctxErr
	}
	switch {
	case errors.Is(err, ErrSecretDetected):
		return secretDetectedResult("write", target, err), nil
	case errors.Is(err, ErrVersionConflict):
		return versionConflictResult("write", target, reqExpectedVersion, err), nil
	case errors.Is(err, ErrAlreadyExists), errors.Is(err, fs.ErrExist):
		msg := fmt.Sprintf("cannot create %s because it already exists (create_only=true); call read on %q first and retry write with expected_version or use edit", target.ResolvedTarget, formatRetryTarget(target))
		return errorResult("already_exists", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return errorResult("not_found", target.ResolvedTarget, fmt.Sprintf("cannot write %s because target resource was not found: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrInvalidResourceTarget):
		return errorResult("invalid_arguments", target.ResolvedTarget, fmt.Sprintf("invalid write target %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrCapabilityUnavailable):
		writerLabel := "workspace file writer"
		if target.Kind == ResourceKindMemory {
			writerLabel = "memory writer"
		}
		return errorResult("capability_unavailable", target.ResolvedTarget, fmt.Sprintf("%s is unavailable for %s: %v", writerLabel, target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	default:
		return errorResult("write_failed", target.ResolvedTarget, fmt.Sprintf("failed to write %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	}
}

// secretDetectedResult never formats err.Error() or target.ResolvedTarget so plaintext credentials
// cannot leak even if embedded in backend error text or the target filename.
func secretDetectedResult(op string, target ResourceTarget, err error) core.Result {
	rule := ""
	var secErr *SecretDetectedError
	if errors.As(err, &secErr) && secErr != nil {
		rule = strings.TrimSpace(secErr.Rule)
	}
	var msg string
	if rule != "" {
		msg = fmt.Sprintf("%s on %s resource was blocked because secret detection rule %q matched; remove plaintext credentials or tokens and retry with a redacted reference instead", op, target.Kind, rule)
	} else {
		msg = fmt.Sprintf("%s on %s resource was blocked because potential secret or credential material was detected; remove plaintext credentials or tokens and retry with a redacted reference instead", op, target.Kind)
	}
	return errorResult(
		"secret_detected",
		"",
		msg,
		"resource_kind", string(target.Kind),
		"rule", rule,
	)
}

func versionConflictResult(op string, target ResourceTarget, reqExpectedVersion string, err error) core.Result {
	expected := strings.TrimSpace(reqExpectedVersion)
	current := ""
	missing := false
	var vcErr *VersionConflictError
	if errors.As(err, &vcErr) && vcErr != nil {
		expected = cmp.Or(strings.TrimSpace(vcErr.ExpectedVersion), expected)
		current = vcErr.CurrentVersion
		missing = vcErr.Missing
	}

	retryTarget := formatRetryTarget(target)
	if missing {
		noun := "the file no longer exists on disk"
		if target.Kind == ResourceKindMemory {
			noun = "the memory resource no longer exists"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "version conflict during %s on %s: %s and was not overwritten", op, target.ResolvedTarget, noun)
		if expected != "" {
			fmt.Fprintf(&b, " (expected_version=%q)", expected)
		}
		if op == "edit" {
			fmt.Fprintf(&b, ". Verify whether %q was deleted or moved; use write without expected_version (or with create_only=true) to recreate it.", retryTarget)
		} else {
			fmt.Fprintf(&b, ". Verify whether %q was deleted or moved; omit expected_version (or set create_only=true) to recreate it.", retryTarget)
		}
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
	if op == "write" && target.Kind == ResourceKindMemory && expected == "" {
		fmt.Fprintf(&b, "version conflict during %s on %s: overwriting an existing memory resource requires expected_version", op, target.ResolvedTarget)
		if current != "" {
			fmt.Fprintf(&b, " (current_version=%q)", current)
		}
		fmt.Fprintf(&b, ". Call read on %q to inspect the latest content and version fingerprint, then retry %s with expected_version.", retryTarget, op)
	} else {
		noun := "the file"
		if target.Kind == ResourceKindMemory {
			noun = "the memory resource"
		}
		fmt.Fprintf(&b, "version conflict during %s on %s: %s was modified since your last read and was not overwritten", op, target.ResolvedTarget, noun)
		if expected != "" || current != "" {
			fmt.Fprintf(&b, " (expected_version=%q", expected)
			if current != "" {
				fmt.Fprintf(&b, ", current_version=%q", current)
			}
			b.WriteByte(')')
		}
		fmt.Fprintf(&b, ". Call read on %q to inspect the latest content and version fingerprint, then retry %s with the updated expected_version.", retryTarget, op)
	}

	return errorResult(
		"version_conflict",
		target.ResolvedTarget,
		b.String(),
		"resource_kind", string(target.Kind),
		"expected_version", expected,
		"current_version", current,
	)
}
