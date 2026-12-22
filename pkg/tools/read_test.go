package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/tools"
)

type stubFileReader struct {
	fn func(ctx context.Context, req tools.ReadFileRequest) (tools.ReadFileResult, error)
}

func (s stubFileReader) ReadFile(ctx context.Context, req tools.ReadFileRequest) (tools.ReadFileResult, error) {
	return s.fn(ctx, req)
}

type stubBlobReader struct {
	fn func(ctx context.Context, req tools.ReadBlobRequest) (tools.ReadBlobResult, error)
}

func (s stubBlobReader) ReadBlob(ctx context.Context, req tools.ReadBlobRequest) (tools.ReadBlobResult, error) {
	return s.fn(ctx, req)
}

type stubWebReader struct {
	fn func(ctx context.Context, req tools.ReadWebRequest) (tools.ReadWebResult, error)
}

func (s stubWebReader) ReadWeb(ctx context.Context, req tools.ReadWebRequest) (tools.ReadWebResult, error) {
	return s.fn(ctx, req)
}

type stubKnowledgeReader struct {
	fn func(ctx context.Context, req tools.ReadKnowledgeRequest) (tools.ReadKnowledgeResult, error)
}

func (s stubKnowledgeReader) ReadKnowledge(ctx context.Context, req tools.ReadKnowledgeRequest) (tools.ReadKnowledgeResult, error) {
	return s.fn(ctx, req)
}

func TestReadTool_SchemaIsolationAndClassifyCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rt := tools.NewReadTool(tools.ReadDeps{})
	schema1 := rt.Schema()
	if strings.Contains(string(schema1), "skill://") || strings.Contains(rt.Description(), "skill://") {
		t.Fatalf("read schema/description must not advertise removed skill:// scheme")
	}
	if !strings.Contains(string(schema1), "memory://") || !strings.Contains(rt.Description(), "memory://") {
		t.Fatalf("read schema/description must mention memory://")
	}
	schema1[0] = 'X'
	if bytes.Equal(rt.Schema(), schema1) {
		t.Fatalf("Schema() did not return an independent clone")
	}

	validCases := []struct {
		name       string
		input      string
		wantTarget string
	}{
		{"workspace_path", `{"path":"src/main.go"}`, "workspace:src/main.go"},
		{"workspace_dot_slash", `{"path":"./src/main.go"}`, "workspace:src/main.go"},
		{"canonical_echo_workspace", `{"path":"workspace:src/main.go"}`, "workspace:src/main.go"},
		{"blob_uri", `{"path":"blob://act_123"}`, "blob:act_123"},
		{"canonical_echo_blob", `{"path":"blob:act_123"}`, "blob:act_123"},
		{"web_uri", `{"path":"https://example.com/guide"}`, "web:https://example.com/guide"},
		{"canonical_echo_web", `{"path":"web:https://example.com/guide"}`, "web:https://example.com/guide"},
		{"memory_global_uri", `{"path":"memory://global/MEMORY.md"}`, "memory:global/MEMORY.md"},
		{"memory_project_uri", `{"path":"memory://project/decisions.md"}`, "memory:project/decisions.md"},
		{"canonical_echo_memory", `{"path":"memory:global/MEMORY.md"}`, "memory:global/MEMORY.md"},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			meta, err := core.ResolveCallMetadata(ctx, rt, core.Call{
				ToolName: tools.ToolNameRead,
				Input:    json.RawMessage(tc.input),
			})
			if err != nil {
				t.Fatalf("ResolveCallMetadata(%s) err = %v", tc.input, err)
			}
			if meta.ResolvedTarget != tc.wantTarget || meta.SideEffect != core.SideEffectReadOnly {
				t.Fatalf("meta = %+v, want target=%q side_effect=read_only", meta, tc.wantTarget)
			}
		})
	}

	invalidCases := []struct {
		name  string
		input string
	}{
		{"empty_body", ``},
		{"non_object", `["a.go"]`},
		{"malformed_json", `{"path":`},
		{"missing_path", `{}`},
		{"unknown_field", `{"path":"a.go","start_line":50}`},
		{"trailing_json_object", `{"path":"a.go"}{"extra":1}`},
		{"negative_offset", `{"path":"a.go","offset":-1}`},
		{"negative_limit", `{"path":"a.go","limit":-5}`},
		{"canonical_file_relative", `{"path":"file:relative.txt"}`},
		{"drive_relative", `{"path":"c:foo.txt"}`},
		{"removed_skill_uri", `{"path":"skill://dream/SKILL.md"}`},
		{"removed_skill_canonical", `{"path":"skill:dream/SKILL.md"}`},
	}

	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()
			meta, err := core.ResolveCallMetadata(ctx, rt, core.Call{
				ToolName: tools.ToolNameRead,
				Input:    json.RawMessage(tc.input),
			})
			if err == nil {
				t.Fatalf("ResolveCallMetadata(%s) succeeded with %+v, want error", tc.input, meta)
			}
			if meta.SideEffect != core.SideEffectUnknown {
				t.Fatalf("failed ClassifyCall side_effect = %q, want unknown", meta.SideEffect)
			}
		})
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rt.ClassifyCall(canceledCtx, core.Call{Input: json.RawMessage(`{"path":"a.go"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClassifyCall(canceled) err = %v, want context.Canceled", err)
	}
}

func TestReadTool_WorkspaceReadPaginationVersionAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var captured tools.ReadFileRequest
	rt := tools.NewReadTool(tools.ReadDeps{
		Files: stubFileReader{fn: func(_ context.Context, req tools.ReadFileRequest) (tools.ReadFileResult, error) {
			captured = req
			switch req.Path {
			case "pkg/app.go":
				return tools.ReadFileResult{
					Path:       "pkg/app.go",
					Content:    "package app\nfunc Run() {}",
					Version:    "sha256:abc123",
					StartLine:  1,
					EndLine:    2,
					TotalLines: 10,
					TotalBytes: 256,
					Truncated:  true,
					NextOffset: 3,
				}, nil
			case "empty.txt":
				return tools.ReadFileResult{
					Path:       "empty.txt",
					Version:    "sha256:empty",
					TotalLines: 0,
				}, nil
			case "short.txt":
				return tools.ReadFileResult{
					Path:       "short.txt",
					Version:    "sha256:short",
					TotalLines: 3,
				}, nil
			case "image.png":
				return tools.ReadFileResult{
					Path:       "image.png",
					Version:    "sha256:bin",
					TotalBytes: 1024,
					IsBinary:   true,
				}, nil
			case "missing.go":
				return tools.ReadFileResult{}, fs.ErrNotExist
			case "bin_err.dat":
				return tools.ReadFileResult{}, tools.ErrBinaryFile
			case "unavail.go":
				return tools.ReadFileResult{}, fmt.Errorf("%w: workspace not mounted", tools.ErrCapabilityUnavailable)
			case "io_err.go":
				return tools.ReadFileResult{}, errors.New("disk read timeout")
			case "sub_timeout.go":
				return tools.ReadFileResult{}, fmt.Errorf("backend read timed out: %w", context.DeadlineExceeded)
			default:
				return tools.ReadFileResult{}, errors.New("unexpected path")
			}
		}},
	})

	// Paginated read with version fingerprint and truncation continuation hint.
	res, err := rt.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameRead,
		SessionID: "sess_1",
		Input:     json.RawMessage(`{"path":"./pkg/app.go","offset":1,"limit":2}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("workspace read failed: res=%+v err=%v", res, err)
	}
	if captured.SessionID != "sess_1" || captured.Path != "pkg/app.go" || captured.Offset != 1 || captured.Limit != 2 {
		t.Fatalf("captured request = %+v", captured)
	}
	if res.Metadata["version"] != "sha256:abc123" || res.Metadata["truncated"] != "true" || res.Metadata["next_offset"] != "3" || res.Metadata["total_lines"] != "10" {
		t.Fatalf("unexpected metadata: %+v", res.Metadata)
	}
	for _, want := range []string{"target: workspace:pkg/app.go", "version: sha256:abc123", "lines: 1-2 / 10 (truncated; pass offset=3 to continue)", "package app"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q:\n%s", want, res.Output)
		}
	}

	// Empty file.
	emptyRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"empty.txt"}`)})
	if err != nil || emptyRes.IsError || !strings.Contains(emptyRes.Output, "lines: 0 / 0 (empty)") {
		t.Fatalf("empty file res=%+v err=%v", emptyRes, err)
	}

	// Offset past EOF.
	pastRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"short.txt","offset":20}`)})
	if err != nil || pastRes.IsError || !strings.Contains(pastRes.Output, "offset 20 exceeds total lines 3") {
		t.Fatalf("past EOF res=%+v err=%v", pastRes, err)
	}

	// Binary result flagged in ReadFileResult.
	binRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"image.png"}`)})
	if err != nil || binRes.IsError || binRes.Metadata["is_binary"] != "true" || !strings.Contains(binRes.Output, "binary: true") {
		t.Fatalf("binary result res=%+v err=%v", binRes, err)
	}

	// Error mappings.
	errCases := []struct {
		path     string
		wantCode string
	}{
		{"missing.go", "not_found"},
		{"bin_err.dat", "binary_file"},
		{"unavail.go", "capability_unavailable"},
		{"io_err.go", "read_failed"},
		{"sub_timeout.go", "read_failed"},
	}
	for _, tc := range errCases {
		r, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"` + tc.path + `"}`)})
		if err != nil {
			t.Fatalf("path %s returned fatal err = %v, want tool error result", tc.path, err)
		}
		if !r.IsError || r.Metadata["error_code"] != tc.wantCode {
			t.Fatalf("path %s result = %+v, want error_code=%q", tc.path, r, tc.wantCode)
		}
	}

	// Caller context cancellation propagates as Go error (never swallowed as tool result).
	execCtx, cancel := context.WithCancel(ctx)
	cancelRT := tools.NewReadTool(tools.ReadDeps{
		Files: stubFileReader{fn: func(c context.Context, _ tools.ReadFileRequest) (tools.ReadFileResult, error) {
			cancel()
			return tools.ReadFileResult{}, c.Err()
		}},
	})
	if _, err := cancelRT.Execute(execCtx, core.Call{Input: json.RawMessage(`{"path":"a.go"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancel err = %v, want context.Canceled", err)
	}
}

func TestReadTool_BlobWebKnowledgeAndMissingBackends(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unwired := tools.NewReadTool(tools.ReadDeps{})
	for _, rawTarget := range []string{"src/main.go", "blob://act_1", "https://example.com", "memory://global/MEMORY.md"} {
		in, _ := json.Marshal(map[string]string{"path": rawTarget})
		res, err := unwired.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, Input: in})
		if err != nil {
			t.Fatalf("unwired Execute(%s) err = %v", rawTarget, err)
		}
		if !res.IsError || res.Metadata["error_code"] != "capability_unavailable" {
			t.Fatalf("unwired Execute(%s) = %+v, want capability_unavailable", rawTarget, res)
		}
	}

	for _, invalidTarget := range []string{"file:escape", "skill://dream/SKILL.md", "skill:dream/SKILL.md"} {
		in, _ := json.Marshal(map[string]string{"path": invalidTarget})
		badRes, err := unwired.Execute(ctx, core.Call{Input: in})
		if err != nil || !badRes.IsError || badRes.Metadata["error_code"] != "invalid_arguments" {
			t.Fatalf("invalid args(%s) res=%+v err=%v", invalidTarget, badRes, err)
		}
	}

	// Wired blob, web, and knowledge readers.
	blobDir := t.TempDir()
	writeBlobFile(t, blobDir, "act_9.txt", "first\nsecond\n")

	var capturedKnowledge []tools.ReadKnowledgeRequest
	var capturedBlobReq tools.ReadBlobRequest
	fsBlobs := tools.NewFSBlobReader(blobDir)
	rt := tools.NewReadTool(tools.ReadDeps{
		Blobs: stubBlobReader{fn: func(c context.Context, req tools.ReadBlobRequest) (tools.ReadBlobResult, error) {
			capturedBlobReq = req
			return fsBlobs.ReadBlob(c, req)
		}},
		Web: stubWebReader{fn: func(_ context.Context, req tools.ReadWebRequest) (tools.ReadWebResult, error) {
			switch req.URL {
			case "https://slow.example/doc":
				return tools.ReadWebResult{}, fmt.Errorf("Get %s: %w", req.URL, context.DeadlineExceeded)
			case "https://stream.example/page":
				return tools.ReadWebResult{
					URL:        req.URL,
					Content:    "partial web content",
					Truncated:  true,
					NextOffset: 51,
				}, nil
			default:
				return tools.ReadWebResult{
					URL:         req.URL,
					FinalURL:    "https://docs.example.com/v2",
					Title:       "Example Docs",
					ContentType: "text/markdown",
					Content:     "# Hello Web",
					StartLine:   1,
					EndLine:     1,
					TotalLines:  1,
				}, nil
			}
		}},
		Knowledge: stubKnowledgeReader{fn: func(_ context.Context, req tools.ReadKnowledgeRequest) (tools.ReadKnowledgeResult, error) {
			capturedKnowledge = append(capturedKnowledge, req)
			if req.Path == "project/no-project.md" {
				return tools.ReadKnowledgeResult{}, fmt.Errorf("%w: session has no bound project; use memory://global", tools.ErrInvalidResourceTarget)
			}
			return tools.ReadKnowledgeResult{
				Path:             req.Path,
				Content:          "remembered fact",
				Version:          "sha256:memv3",
				StartLine:        1,
				EndLine:          1,
				TotalLines:       1,
				TotalBytes:       15,
				WrappedLongLines: true,
			}, nil
		}},
	})

	// Blob read forwards SessionID and canonical echo "blob:act_9" works idempotently.
	okBlob, err := rt.Execute(ctx, core.Call{SessionID: "sess_blob", Input: json.RawMessage(`{"path":"blob:act_9"}`)})
	if err != nil || okBlob.IsError || capturedBlobReq.SessionID != "sess_blob" || capturedBlobReq.ActionID != "act_9" {
		t.Fatalf("blob read = (%+v, %v), captured=%+v", okBlob, err, capturedBlobReq)
	}

	// Missing blob with accidental .txt suffix gets actionable hint.
	missBlob, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"blob://act_9.txt"}`)})
	if err != nil || !missBlob.IsError || missBlob.Metadata["error_code"] != "not_found" || !strings.Contains(missBlob.Output, "without the .txt suffix") {
		t.Fatalf("missing blob .txt hint res=%+v err=%v", missBlob, err)
	}

	// Valid web read preserves redirect FinalURL and metadata.
	webRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"https://example.com/old"}`)})
	if err != nil || webRes.IsError {
		t.Fatalf("web read failed: res=%+v err=%v", webRes, err)
	}
	if webRes.Metadata["final_url"] != "https://docs.example.com/v2" || webRes.Metadata["title"] != "Example Docs" || !strings.Contains(webRes.Output, "# Hello Web") {
		t.Fatalf("web read unexpected result: %+v", webRes)
	}

	// Truncated web page with unknown total lines still shows continuation cursor (never "(empty)").
	streamRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"https://stream.example/page"}`)})
	if err != nil || streamRes.IsError {
		t.Fatalf("stream web read failed: res=%+v err=%v", streamRes, err)
	}
	if strings.Contains(streamRes.Output, "(empty)") || !strings.Contains(streamRes.Output, "pass offset=51 to continue") {
		t.Fatalf("truncated unknown-total web header wrong:\n%s", streamRes.Output)
	}

	// Sub-timeout inside WebReader while parent ctx is alive returns recoverable read_failed tool result.
	slowRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"path":"https://slow.example/doc"}`)})
	if err != nil {
		t.Fatalf("backend sub-timeout must not abort as fatal Go error, got: %v", err)
	}
	if !slowRes.IsError || slowRes.Metadata["error_code"] != "read_failed" {
		t.Fatalf("backend sub-timeout result = %+v, want read_failed", slowRes)
	}

	// Contrast: when parent ctx itself is canceled inside WebReader, Execute propagates context.Canceled.
	webCtx, webCancel := context.WithCancel(ctx)
	cancelWebRT := tools.NewReadTool(tools.ReadDeps{
		Web: stubWebReader{fn: func(c context.Context, _ tools.ReadWebRequest) (tools.ReadWebResult, error) {
			webCancel()
			return tools.ReadWebResult{}, c.Err()
		}},
	})
	if _, err := cancelWebRT.Execute(webCtx, core.Call{Input: json.RawMessage(`{"path":"https://slow.example/doc"}`)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("parent canceled web read err = %v, want context.Canceled", err)
	}

	wantKnowledge := []struct {
		uri      string
		wantPath string
	}{
		{"memory://global/MEMORY.md", "global/MEMORY.md"},
		{"memory://project/decisions.md", "project/decisions.md"},
	}
	for i, tc := range wantKnowledge {
		in, _ := json.Marshal(map[string]string{"path": tc.uri})
		kRes, err := rt.Execute(ctx, core.Call{SessionID: "sess_k", Input: in})
		if err != nil || kRes.IsError {
			t.Fatalf("knowledge read(%s) failed: res=%+v err=%v", tc.uri, kRes, err)
		}
		if kRes.Metadata["version"] != "sha256:memv3" || kRes.Metadata["total_bytes"] != "15" || kRes.Metadata["wrapped_long_lines"] != "true" || !strings.Contains(kRes.Output, "remembered fact") {
			t.Fatalf("knowledge read(%s) unexpected result: %+v", tc.uri, kRes)
		}
		gotReq := capturedKnowledge[i]
		if gotReq.SessionID != "sess_k" || gotReq.Path != tc.wantPath {
			t.Fatalf("knowledge req[%d] = %+v, want path=%q", i, gotReq, tc.wantPath)
		}
	}

	noProjRes, err := rt.Execute(ctx, core.Call{SessionID: "sess_k", Input: json.RawMessage(`{"path":"memory://project/no-project.md"}`)})
	if err != nil || !noProjRes.IsError || noProjRes.Metadata["error_code"] != "invalid_arguments" || noProjRes.Metadata["resource_kind"] != string(tools.ResourceKindMemory) {
		t.Fatalf("backend invalid memory target = (%+v, %v), want invalid_arguments", noProjRes, err)
	}

	beforeCalls := len(capturedKnowledge)
	for _, badMemURI := range []string{"memory://project/../global/n.md", "memory://global//abs.md", "memory://global/.x/../n.md"} {
		in, _ := json.Marshal(map[string]string{"path": badMemURI})
		badRes, err := rt.Execute(ctx, core.Call{SessionID: "sess_k", Input: in})
		if err != nil || !badRes.IsError || badRes.Metadata["error_code"] != "invalid_arguments" {
			t.Fatalf("Execute(%s) = (%+v, %v), want invalid_arguments", badMemURI, badRes, err)
		}
	}
	if len(capturedKnowledge) != beforeCalls {
		t.Fatalf("invalid memory read paths must never reach KnowledgeReader, got %d extra calls", len(capturedKnowledge)-beforeCalls)
	}
}

func TestReadTool_ConcurrentExecute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rt := tools.NewReadTool(tools.ReadDeps{
		Files: stubFileReader{fn: func(_ context.Context, req tools.ReadFileRequest) (tools.ReadFileResult, error) {
			return tools.ReadFileResult{
				Path:       req.Path,
				Content:    "content:" + req.Path,
				Version:    "v-" + req.Path,
				StartLine:  1,
				EndLine:    1,
				TotalLines: 1,
			}, nil
		}},
	})

	const n = 16
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := fmt.Sprintf("dir/file_%d.go", idx)
			in, _ := json.Marshal(map[string]string{"path": p})
			res, err := rt.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, Input: in})
			if err != nil || res.IsError || res.Metadata["version"] != "v-"+p {
				errCh <- fmt.Errorf("goroutine %d failed: res=%+v err=%w", idx, res, err)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
