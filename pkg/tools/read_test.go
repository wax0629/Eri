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
	schema1[0] = 'X'
	if bytes.Equal(rt.Schema(), schema1) {
		t.Fatalf("Schema() did not return an independent clone")
	}

	validCases := []struct {
		name       string
		input      string
		wantTarget string
	}{
		{"workspace_via_target", `{"target":"src/main.go"}`, "workspace:src/main.go"},
		{"workspace_via_path_alias", `{"path":"./src/main.go"}`, "workspace:src/main.go"},
		{"matching_target_and_path", `{"target":"src/main.go","path":"./src/main.go"}`, "workspace:src/main.go"},
		{"blob_uri", `{"target":"blob://act_123"}`, "blob:act_123"},
		{"web_uri", `{"target":"https://example.com/guide"}`, "web:https://example.com/guide"},
		{"memory_uri", `{"target":"memory://global/MEMORY.md"}`, "memory:global/MEMORY.md"},
		{"skill_uri", `{"target":"skill://dream/SKILL.md"}`, "skill:dream/SKILL.md"},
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
		{"malformed_json", `{"target":`},
		{"missing_target_and_path", `{}`},
		{"disagreeing_target_and_path", `{"target":"a.go","path":"b.go"}`},
		{"invalid_target_with_valid_path", `{"target":"../escape","path":"a.go"}`},
		{"valid_target_with_invalid_path", `{"target":"a.go","path":"../escape"}`},
		{"negative_offset", `{"target":"a.go","offset":-1}`},
		{"negative_limit", `{"target":"a.go","limit":-5}`},
		{"parent_escape", `{"path":"../etc/passwd"}`},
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
	if _, err := rt.ClassifyCall(canceledCtx, core.Call{Input: json.RawMessage(`{"target":"a.go"}`)}); !errors.Is(err, context.Canceled) {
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
			case "cancel.go":
				return tools.ReadFileResult{}, context.DeadlineExceeded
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
	emptyRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"empty.txt"}`)})
	if err != nil || emptyRes.IsError || !strings.Contains(emptyRes.Output, "lines: 0 / 0 (empty)") {
		t.Fatalf("empty file res=%+v err=%v", emptyRes, err)
	}

	// Offset past EOF.
	pastRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"short.txt","offset":20}`)})
	if err != nil || pastRes.IsError || !strings.Contains(pastRes.Output, "offset 20 exceeds total lines 3") {
		t.Fatalf("past EOF res=%+v err=%v", pastRes, err)
	}

	// Binary result flagged in ReadFileResult.
	binRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"image.png"}`)})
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
	}
	for _, tc := range errCases {
		r, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"` + tc.path + `"}`)})
		if err != nil {
			t.Fatalf("path %s returned fatal err = %v, want tool error result", tc.path, err)
		}
		if !r.IsError || r.Metadata["error_code"] != tc.wantCode {
			t.Fatalf("path %s result = %+v, want error_code=%q", tc.path, r, tc.wantCode)
		}
	}

	// Context error propagates as Go error (never swallowed as tool result).
	if _, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"cancel.go"}`)}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context error = %v, want DeadlineExceeded", err)
	}
}

func TestReadTool_BlobWebKnowledgeAndMissingBackends(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// All readers nil -> structured capability_unavailable, never panics.
	unwired := tools.NewReadTool(tools.ReadDeps{})
	for _, rawTarget := range []string{"src/main.go", "blob://act_1", "https://example.com", "memory://global/MEMORY.md", "skill://dream/SKILL.md"} {
		in, _ := json.Marshal(map[string]string{"target": rawTarget})
		res, err := unwired.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, Input: in})
		if err != nil {
			t.Fatalf("unwired Execute(%s) err = %v", rawTarget, err)
		}
		if !res.IsError || res.Metadata["error_code"] != "capability_unavailable" {
			t.Fatalf("unwired Execute(%s) = %+v, want capability_unavailable", rawTarget, res)
		}
	}

	// Invalid arguments return IsError result cleanly.
	badRes, err := unwired.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"../escape"}`)})
	if err != nil || !badRes.IsError || badRes.Metadata["error_code"] != "invalid_arguments" {
		t.Fatalf("invalid args res=%+v err=%v", badRes, err)
	}

	// Wired blob, web, and knowledge readers.
	blobDir := t.TempDir()
	writeBlobFile(t, blobDir, "act_9.txt", "first\nsecond\n")

	rt := tools.NewReadTool(tools.ReadDeps{
		Blobs: tools.NewFSBlobReader(blobDir),
		Web: stubWebReader{fn: func(_ context.Context, req tools.ReadWebRequest) (tools.ReadWebResult, error) {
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
		}},
		Knowledge: stubKnowledgeReader{fn: func(_ context.Context, req tools.ReadKnowledgeRequest) (tools.ReadKnowledgeResult, error) {
			return tools.ReadKnowledgeResult{
				Kind:       req.Kind,
				Path:       req.Path,
				Content:    "remembered fact",
				Version:    "mem:v3",
				StartLine:  1,
				EndLine:    1,
				TotalLines: 1,
			}, nil
		}},
	})

	// Missing blob with accidental .txt suffix gets actionable hint.
	missBlob, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"blob://act_9.txt"}`)})
	if err != nil || !missBlob.IsError || missBlob.Metadata["error_code"] != "not_found" || !strings.Contains(missBlob.Output, "without the .txt suffix") {
		t.Fatalf("missing blob .txt hint res=%+v err=%v", missBlob, err)
	}

	// Valid web read preserves redirect FinalURL and metadata.
	webRes, err := rt.Execute(ctx, core.Call{Input: json.RawMessage(`{"target":"https://example.com/old"}`)})
	if err != nil || webRes.IsError {
		t.Fatalf("web read failed: res=%+v err=%v", webRes, err)
	}
	if webRes.Metadata["final_url"] != "https://docs.example.com/v2" || webRes.Metadata["title"] != "Example Docs" || !strings.Contains(webRes.Output, "# Hello Web") {
		t.Fatalf("web read unexpected result: %+v", webRes)
	}

	// Valid memory and skill reads route through KnowledgeReader with version preserved.
	for _, uri := range []string{"memory://global/MEMORY.md", "skill://dream/SKILL.md"} {
		in, _ := json.Marshal(map[string]string{"target": uri})
		kRes, err := rt.Execute(ctx, core.Call{Input: in})
		if err != nil || kRes.IsError {
			t.Fatalf("knowledge read(%s) failed: res=%+v err=%v", uri, kRes, err)
		}
		if kRes.Metadata["version"] != "mem:v3" || !strings.Contains(kRes.Output, "remembered fact") {
			t.Fatalf("knowledge read(%s) unexpected result: %+v", uri, kRes)
		}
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
			in, _ := json.Marshal(map[string]string{"target": p})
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
