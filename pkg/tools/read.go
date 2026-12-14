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
	// ToolNameRead is the canonical tool name for the standard read tool.
	ToolNameRead = "read"
)

var readToolSchema = []byte(`{"type":"object","properties":{"target":{"type":"string","description":"Resource to read: workspace relative path (e.g. src/main.go), blob://<action_id>, http(s)://<url>, memory://<path>, or skill://<path>."},"path":{"type":"string","description":"Alias for target when reading a workspace file or resource URI."},"offset":{"type":"integer","minimum":1,"description":"Optional 1-based starting line number for paginated reads."},"limit":{"type":"integer","minimum":1,"description":"Optional maximum number of lines to return."}},"additionalProperties":false}`)

// ReadDeps wires optional narrow resource readers into ReadTool.
// Any nil reader returns a structured capability-unavailable error for its ResourceKind without panicking.
type ReadDeps struct {
	Files     FileReader
	Blobs     BlobReader
	Web       WebReader
	Knowledge KnowledgeReader
}

// ReadTool implements the model-visible standard "read" tool (core.Tool + core.CallClassifier).
// It is stateless and safe for concurrent Execute calls.
type ReadTool struct {
	deps ReadDeps
}

// NewReadTool constructs a standard read tool backed by deps.
func NewReadTool(deps ReadDeps) *ReadTool {
	return &ReadTool{deps: deps}
}

// Name returns "read".
func (t *ReadTool) Name() string { return ToolNameRead }

// Description returns the model-facing description of the read tool.
func (t *ReadTool) Description() string {
	return "Read a bounded slice of a workspace file, externalized action output blob (blob://<action_id>), web page (http(s)://), memory (memory://), or skill (skill://). Returns line bounds, truncation hints, and version fingerprints for safe follow-up edit/write calls."
}

// Schema returns a cloned copy of the read tool's JSON Schema.
func (t *ReadTool) Schema() json.RawMessage { return bytes.Clone(readToolSchema) }

// SideEffect returns core.SideEffectReadOnly.
func (t *ReadTool) SideEffect() core.SideEffect { return core.SideEffectReadOnly }

type readInput struct {
	Target string `json:"target,omitempty"`
	Path   string `json:"path,omitempty"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func parseReadInput(raw json.RawMessage) (readInput, ResourceTarget, error) {
	var in readInput
	if err := decodeJSONObject(raw, &in); err != nil {
		return readInput{}, ResourceTarget{}, err
	}
	if in.Offset < 0 {
		return readInput{}, ResourceTarget{}, fmt.Errorf("%w: offset must be >= 1, got %d", ErrInvalidResourceTarget, in.Offset)
	}
	if in.Limit < 0 {
		return readInput{}, ResourceTarget{}, fmt.Errorf("%w: limit must be >= 1, got %d", ErrInvalidResourceTarget, in.Limit)
	}

	switch {
	case in.Target != "" && in.Path != "":
		tTarget, err := ParseResourceTarget(in.Target)
		if err != nil {
			return readInput{}, ResourceTarget{}, err
		}
		tPath, err := ParseResourceTarget(in.Path)
		if err != nil {
			return readInput{}, ResourceTarget{}, err
		}
		if tTarget.ResolvedTarget != tPath.ResolvedTarget {
			return readInput{}, ResourceTarget{}, fmt.Errorf("%w: target (%q) and path (%q) disagree; provide only one", ErrInvalidResourceTarget, in.Target, in.Path)
		}
		return in, tTarget, nil
	case in.Target != "":
		parsed, err := ParseResourceTarget(in.Target)
		return in, parsed, err
	case in.Path != "":
		parsed, err := ParseResourceTarget(in.Path)
		return in, parsed, err
	default:
		return readInput{}, ResourceTarget{}, fmt.Errorf("%w: target (or path) is required", ErrInvalidResourceTarget)
	}
}

// ClassifyCall resolves the canonical target (workspace:..., blob:..., web:..., memory:..., skill:...)
// while preserving SideEffectReadOnly.
func (t *ReadTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	_, target, err := parseReadInput(call.Input)
	if err != nil {
		return core.CallMetadata{SideEffect: core.SideEffectUnknown}, err
	}
	return core.CallMetadata{
		ResolvedTarget: target.ResolvedTarget,
		SideEffect:     core.SideEffectReadOnly,
	}, nil
}

// Execute parses the target, dispatches to the matching injected reader, and formats
// structured output including version fingerprints and pagination hints.
func (t *ReadTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return core.Result{}, err
	}
	in, target, err := parseReadInput(call.Input)
	if err != nil {
		return errorResult("invalid_arguments", "", fmt.Sprintf("invalid read arguments: %v", err)), nil
	}

	switch target.Kind {
	case ResourceKindWorkspaceFile:
		return t.execWorkspaceRead(ctx, call, in, target)
	case ResourceKindBlob:
		return t.execBlobRead(ctx, in, target)
	case ResourceKindWebURL:
		return t.execWebRead(ctx, call, in, target)
	case ResourceKindMemory, ResourceKindSkill:
		return t.execKnowledgeRead(ctx, call, in, target)
	default:
		return errorResult("unsupported_target", target.ResolvedTarget, fmt.Sprintf("unsupported read resource kind %q", target.Kind)), nil
	}
}

func (t *ReadTool) execWorkspaceRead(ctx context.Context, call core.Call, in readInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Files == nil {
		return unavailableResult(target, "workspace file reader is not configured in this runtime"), nil
	}
	res, err := t.deps.Files.ReadFile(ctx, ReadFileRequest{
		SessionID: call.SessionID,
		Path:      target.Locator,
		Offset:    in.Offset,
		Limit:     in.Limit,
	})
	if err != nil {
		return handleReadError(ctx, target, err)
	}

	displayPath := cmp.Or(res.Path, target.Locator)
	meta := map[string]string{
		"resource_kind": string(target.Kind),
		"target":        target.ResolvedTarget,
		"path":          displayPath,
		"start_line":    strconv.Itoa(res.StartLine),
		"end_line":      strconv.Itoa(res.EndLine),
		"total_lines":   strconv.Itoa(res.TotalLines),
		"truncated":     strconv.FormatBool(res.Truncated),
	}
	if res.Version != "" {
		meta["version"] = res.Version
	}
	if res.TotalBytes > 0 {
		meta["total_bytes"] = strconv.FormatInt(res.TotalBytes, 10)
	}
	if res.Truncated && res.NextOffset > 0 {
		meta["next_offset"] = strconv.Itoa(res.NextOffset)
	}
	if res.IsBinary {
		meta["is_binary"] = "true"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	if res.Version != "" {
		fmt.Fprintf(&b, "version: %s\n", res.Version)
	}
	if res.IsBinary {
		fmt.Fprintf(&b, "binary: true (bytes=%d; binary file cannot be edited as text)", res.TotalBytes)
		return core.Result{Output: b.String(), Metadata: meta}, nil
	}
	writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset)
	if res.Content != "" || res.StartLine > 0 {
		b.WriteString("\n---\n")
		b.WriteString(res.Content)
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *ReadTool) execBlobRead(ctx context.Context, in readInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Blobs == nil {
		return unavailableResult(target, "action blob reader is not configured in this runtime"), nil
	}
	res, err := t.deps.Blobs.ReadBlob(ctx, ReadBlobRequest{
		ActionID: target.Locator,
		Offset:   in.Offset,
		Limit:    in.Limit,
	})
	if err != nil {
		if isContextError(ctx, err) {
			return core.Result{}, err
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			msg := fmt.Sprintf("action output blob %s was not found on this machine (it may only exist on the original execution device or have no externalized blob)", target.ResolvedTarget)
			if strings.HasSuffix(target.Locator, ".txt") {
				msg += "; pass blob://<action_id> without the .txt suffix"
			}
			return errorResult("not_found", target.ResolvedTarget, msg, "resource_kind", string(target.Kind)), nil
		}
		return handleReadError(ctx, target, err)
	}

	meta := map[string]string{
		"resource_kind": string(target.Kind),
		"target":        target.ResolvedTarget,
		"action_id":     cmp.Or(res.ActionID, target.Locator),
		"start_line":    strconv.Itoa(res.StartLine),
		"end_line":      strconv.Itoa(res.EndLine),
		"total_lines":   strconv.Itoa(res.TotalLines),
		"truncated":     strconv.FormatBool(res.Truncated),
	}
	if res.TotalBytes > 0 {
		meta["total_bytes"] = strconv.FormatInt(res.TotalBytes, 10)
	}
	if res.Truncated && res.NextOffset > 0 {
		meta["next_offset"] = strconv.Itoa(res.NextOffset)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset)
	if res.Content != "" || res.StartLine > 0 {
		b.WriteString("\n---\n")
		b.WriteString(res.Content)
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *ReadTool) execWebRead(ctx context.Context, call core.Call, in readInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Web == nil {
		return unavailableResult(target, "web reader is not enabled in this runtime"), nil
	}
	res, err := t.deps.Web.ReadWeb(ctx, ReadWebRequest{
		SessionID: call.SessionID,
		URL:       target.Locator,
		Offset:    in.Offset,
		Limit:     in.Limit,
	})
	if err != nil {
		return handleReadError(ctx, target, err)
	}

	urlStr := cmp.Or(res.URL, target.Locator)
	meta := map[string]string{
		"resource_kind": string(target.Kind),
		"target":        target.ResolvedTarget,
		"url":           urlStr,
		"truncated":     strconv.FormatBool(res.Truncated),
	}
	if res.FinalURL != "" && res.FinalURL != urlStr {
		meta["final_url"] = res.FinalURL
	}
	if res.Title != "" {
		meta["title"] = res.Title
	}
	if res.ContentType != "" {
		meta["content_type"] = res.ContentType
	}
	if res.TotalLines > 0 || res.StartLine > 0 {
		meta["start_line"] = strconv.Itoa(res.StartLine)
		meta["end_line"] = strconv.Itoa(res.EndLine)
		meta["total_lines"] = strconv.Itoa(res.TotalLines)
	}
	if res.Truncated && res.NextOffset > 0 {
		meta["next_offset"] = strconv.Itoa(res.NextOffset)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	if res.FinalURL != "" && res.FinalURL != urlStr {
		fmt.Fprintf(&b, "final_url: %s\n", res.FinalURL)
	}
	if res.Title != "" {
		fmt.Fprintf(&b, "title: %s\n", res.Title)
	}
	if res.ContentType != "" {
		fmt.Fprintf(&b, "content_type: %s\n", res.ContentType)
	}
	if res.TotalLines > 0 || res.StartLine > 0 || res.Truncated {
		writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset)
		b.WriteString("\n")
	}
	b.WriteString("---\n")
	b.WriteString(res.Content)
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *ReadTool) execKnowledgeRead(ctx context.Context, call core.Call, in readInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Knowledge == nil {
		return unavailableResult(target, fmt.Sprintf("%s reader is not enabled in this runtime", target.Kind)), nil
	}
	res, err := t.deps.Knowledge.ReadKnowledge(ctx, ReadKnowledgeRequest{
		SessionID: call.SessionID,
		Kind:      target.Kind,
		Path:      target.Locator,
		Offset:    in.Offset,
		Limit:     in.Limit,
	})
	if err != nil {
		return handleReadError(ctx, target, err)
	}

	displayPath := cmp.Or(res.Path, target.Locator)
	meta := map[string]string{
		"resource_kind": string(target.Kind),
		"target":        target.ResolvedTarget,
		"path":          displayPath,
		"start_line":    strconv.Itoa(res.StartLine),
		"end_line":      strconv.Itoa(res.EndLine),
		"total_lines":   strconv.Itoa(res.TotalLines),
		"truncated":     strconv.FormatBool(res.Truncated),
	}
	if res.Version != "" {
		meta["version"] = res.Version
	}
	if res.Truncated && res.NextOffset > 0 {
		meta["next_offset"] = strconv.Itoa(res.NextOffset)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	if res.Version != "" {
		fmt.Fprintf(&b, "version: %s\n", res.Version)
	}
	writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset)
	if res.Content != "" || res.StartLine > 0 {
		b.WriteString("\n---\n")
		b.WriteString(res.Content)
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func handleReadError(ctx context.Context, target ResourceTarget, err error) (core.Result, error) {
	if isContextError(ctx, err) {
		return core.Result{}, err
	}
	switch {
	case errors.Is(err, ErrCapabilityUnavailable):
		return unavailableResult(target, err.Error()), nil
	case errors.Is(err, ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return errorResult("not_found", target.ResolvedTarget, fmt.Sprintf("resource %s was not found: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	case errors.Is(err, ErrBinaryFile):
		return errorResult("binary_file", target.ResolvedTarget, fmt.Sprintf("resource %s is a binary file and cannot be read as text: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	default:
		return errorResult("read_failed", target.ResolvedTarget, fmt.Sprintf("failed to read %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
	}
}

func unavailableResult(target ResourceTarget, detail string) core.Result {
	return errorResult(
		"capability_unavailable",
		target.ResolvedTarget,
		fmt.Sprintf("%s; cannot read %s", detail, target.ResolvedTarget),
		"resource_kind", string(target.Kind),
	)
}

func writeLineHeader(b *strings.Builder, reqOffset, startLine, endLine, totalLines int, truncated bool, nextOffset int) {
	switch {
	case totalLines == 0 && startLine == 0:
		b.WriteString("lines: 0 / 0 (empty)")
	case startLine == 0 && reqOffset > totalLines && totalLines > 0:
		fmt.Fprintf(b, "lines: 0 / %d (offset %d exceeds total lines %d)", totalLines, reqOffset, totalLines)
	default:
		fmt.Fprintf(b, "lines: %d-%d / %d", startLine, endLine, totalLines)
		if truncated {
			if nextOffset > 0 {
				fmt.Fprintf(b, " (truncated; pass offset=%d to continue)", nextOffset)
			} else {
				b.WriteString(" (truncated)")
			}
		}
	}
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isContextError(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func decodeJSONObject(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: input JSON object is required", ErrInvalidResourceTarget)
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("%w: input must be a JSON object", ErrInvalidResourceTarget)
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("%w: malformed input JSON: %w", ErrInvalidResourceTarget, err)
	}
	return nil
}

func errorResult(code, target, msg string, kv ...string) core.Result {
	meta := make(map[string]string, 2+len(kv)/2)
	if code != "" {
		meta["error_code"] = code
	}
	if target != "" {
		meta["target"] = target
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i] != "" && kv[i+1] != "" {
			meta[kv[i]] = kv[i+1]
		}
	}
	return core.Result{
		Output:   msg,
		IsError:  true,
		Metadata: meta,
	}
}
