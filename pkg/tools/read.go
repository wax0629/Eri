package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"

	"github.com/wax0629/eri/pkg/core"
)

const (
	// ToolNameRead is the canonical tool name for the standard read tool.
	ToolNameRead = "read"
)

var readToolSchema = []byte(`{"type":"object","properties":{"path":{"type":"string","description":"Resource path or URI to read: local file path relative to the session working directory (e.g. src/main.go), absolute or ~/ local path, blob://<action_id>, http(s)://<url>, or memory://global/<rel> / memory://project/<rel>."},"offset":{"type":"integer","minimum":1,"description":"Optional 1-based starting line number for paginated reads."},"limit":{"type":"integer","minimum":1,"description":"Optional maximum number of lines to return."}},"required":["path"],"additionalProperties":false}`)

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
	return "Read a bounded slice of a local file (relative to the session working directory, absolute, or ~ path), externalized action output blob (blob://<action_id>), web page (http(s)://), or Markdown memory resource (memory://global/<rel> or memory://project/<rel>). Returns line bounds, truncation hints, and version fingerprints for safe follow-up edit/write calls."
}

// Schema returns a cloned copy of the read tool's JSON Schema.
func (t *ReadTool) Schema() json.RawMessage { return bytes.Clone(readToolSchema) }

// SideEffect returns core.SideEffectReadOnly.
func (t *ReadTool) SideEffect() core.SideEffect { return core.SideEffectReadOnly }

type readInput struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func parseReadInput(raw json.RawMessage) (readInput, ResourceTarget, error) {
	var in readInput
	if err := decodeJSONObject(raw, &in); err != nil {
		return readInput{}, ResourceTarget{}, err
	}
	if in.Path == "" {
		return readInput{}, ResourceTarget{}, fmt.Errorf("%w: path is required", ErrInvalidResourceTarget)
	}
	if in.Offset < 0 {
		return readInput{}, ResourceTarget{}, fmt.Errorf("%w: offset must be >= 1, got %d", ErrInvalidResourceTarget, in.Offset)
	}
	if in.Limit < 0 {
		return readInput{}, ResourceTarget{}, fmt.Errorf("%w: limit must be >= 1, got %d", ErrInvalidResourceTarget, in.Limit)
	}
	parsed, err := ParseResourceTarget(in.Path)
	if err != nil {
		return readInput{}, ResourceTarget{}, err
	}
	return in, parsed, nil
}

// ClassifyCall resolves the canonical target (workspace:..., file:..., blob:..., web:..., memory:...)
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
		return t.execBlobRead(ctx, call, in, target)
	case ResourceKindWebURL:
		return t.execWebRead(ctx, call, in, target)
	case ResourceKindMemory:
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
	if res.WrappedLongLines {
		meta["wrapped_long_lines"] = "true"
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
	writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset, res.WrappedLongLines)
	if res.Content != "" || res.StartLine > 0 {
		b.WriteString("\n---\n")
		b.WriteString(res.Content)
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *ReadTool) execBlobRead(ctx context.Context, call core.Call, in readInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Blobs == nil {
		return unavailableResult(target, "action blob reader is not configured in this runtime"), nil
	}
	res, err := t.deps.Blobs.ReadBlob(ctx, ReadBlobRequest{
		SessionID: call.SessionID,
		ActionID:  target.Locator,
		Offset:    in.Offset,
		Limit:     in.Limit,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return core.Result{}, ctxErr
		}
		if errors.Is(err, ErrBlobMissingLocally) {
			return errorResult("blob_missing_locally", target.ResolvedTarget, err.Error(), "resource_kind", string(target.Kind)), nil
		}
		if errors.Is(err, ErrBlobUnavailable) {
			return errorResult("blob_unavailable", target.ResolvedTarget, err.Error(), "resource_kind", string(target.Kind)), nil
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
	if res.WrappedLongLines {
		meta["wrapped_long_lines"] = "true"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset, res.WrappedLongLines)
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
		writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset, false)
		b.WriteString("\n")
	}
	b.WriteString("---\n")
	b.WriteString(res.Content)
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func (t *ReadTool) execKnowledgeRead(ctx context.Context, call core.Call, in readInput, target ResourceTarget) (core.Result, error) {
	if t.deps.Knowledge == nil {
		return unavailableResult(target, "memory reader is not enabled in this runtime"), nil
	}
	res, err := t.deps.Knowledge.ReadKnowledge(ctx, ReadKnowledgeRequest{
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
	if res.WrappedLongLines {
		meta["wrapped_long_lines"] = "true"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "target: %s\n", target.ResolvedTarget)
	if res.Version != "" {
		fmt.Fprintf(&b, "version: %s\n", res.Version)
	}
	writeLineHeader(&b, in.Offset, res.StartLine, res.EndLine, res.TotalLines, res.Truncated, res.NextOffset, res.WrappedLongLines)
	if res.Content != "" || res.StartLine > 0 {
		b.WriteString("\n---\n")
		b.WriteString(res.Content)
	}
	return core.Result{Output: b.String(), Metadata: meta}, nil
}

func handleReadError(ctx context.Context, target ResourceTarget, err error) (core.Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return core.Result{}, ctxErr
	}
	switch {
	case errors.Is(err, ErrCapabilityUnavailable):
		return unavailableResult(target, err.Error()), nil
	case errors.Is(err, ErrInvalidResourceTarget):
		return errorResult("invalid_arguments", target.ResolvedTarget, fmt.Sprintf("invalid read target %s: %v", target.ResolvedTarget, err), "resource_kind", string(target.Kind)), nil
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

func writeLineHeader(b *strings.Builder, reqOffset, startLine, endLine, totalLines int, truncated bool, nextOffset int, wrappedLongLines bool) {
	switch {
	case totalLines == 0 && startLine == 0 && !truncated:
		b.WriteString("lines: 0 / 0 (empty)")
	case totalLines == 0 && startLine == 0 && truncated:
		if nextOffset > 0 {
			fmt.Fprintf(b, "lines: unknown (truncated; pass offset=%d to continue)", nextOffset)
		} else {
			b.WriteString("lines: unknown (truncated)")
		}
	case startLine == 0 && reqOffset > totalLines && totalLines > 0:
		fmt.Fprintf(b, "lines: 0 / %d (offset %d exceeds total lines %d)", totalLines, reqOffset, totalLines)
	default:
		fmt.Fprintf(b, "lines: %d-%d / %d", startLine, endLine, totalLines)
		var notes []string
		if wrappedLongLines {
			notes = append(notes, "long lines wrapped into byte-bounded chunks")
		}
		if truncated {
			if nextOffset > 0 {
				notes = append(notes, fmt.Sprintf("truncated; pass offset=%d to continue", nextOffset))
			} else {
				notes = append(notes, "truncated")
			}
		}
		if len(notes) > 0 {
			fmt.Fprintf(b, " (%s)", strings.Join(notes, "; "))
		}
	}
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func decodeJSONObject(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: input JSON object is required", ErrInvalidResourceTarget)
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("%w: input must be a JSON object", ErrInvalidResourceTarget)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid input JSON: %w", ErrInvalidResourceTarget, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: input must contain a single JSON object", ErrInvalidResourceTarget)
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
