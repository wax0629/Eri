package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/tools"
)

func TestFSBlobReader_PaginatedReadAndEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	writeBlobFile(t, dir, "act_lines.txt", "line1\nline2\nline3\nline4\nline5\n")
	writeBlobFile(t, dir, "act_crlf.txt", "alpha\r\n\r\nbeta")
	writeBlobFile(t, dir, "act_empty.txt", "")

	reader := tools.NewFSBlobReader(dir, tools.WithBlobDefaultLimit(2))

	// Page 1 (default limit = 2).
	p1, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_lines"})
	if err != nil {
		t.Fatalf("page 1 error = %v", err)
	}
	if p1.Content != "line1\nline2" || p1.StartLine != 1 || p1.EndLine != 2 || p1.TotalLines != 5 || !p1.Truncated || p1.NextOffset != 3 {
		t.Fatalf("page 1 = %+v", p1)
	}

	// Page 2 using NextOffset.
	p2, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_lines", Offset: p1.NextOffset, Limit: 2})
	if err != nil {
		t.Fatalf("page 2 error = %v", err)
	}
	if p2.Content != "line3\nline4" || p2.StartLine != 3 || p2.EndLine != 4 || p2.TotalLines != 5 || !p2.Truncated || p2.NextOffset != 5 {
		t.Fatalf("page 2 = %+v", p2)
	}

	// Page 3 reaches EOF cleanly.
	p3, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_lines", Offset: p2.NextOffset, Limit: 2})
	if err != nil {
		t.Fatalf("page 3 error = %v", err)
	}
	if p3.Content != "line5" || p3.StartLine != 5 || p3.EndLine != 5 || p3.TotalLines != 5 || p3.Truncated || p3.NextOffset != 0 {
		t.Fatalf("page 3 = %+v", p3)
	}

	// Offset past EOF reports TotalLines without error.
	past, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_lines", Offset: 99, Limit: 10})
	if err != nil {
		t.Fatalf("past EOF error = %v", err)
	}
	if past.Content != "" || past.StartLine != 0 || past.EndLine != 0 || past.TotalLines != 5 || past.Truncated || past.NextOffset != 0 {
		t.Fatalf("past EOF = %+v", past)
	}

	// CRLF and preserved blank line without trailing newline.
	crlf, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_crlf", Offset: 1, Limit: 10})
	if err != nil {
		t.Fatalf("crlf error = %v", err)
	}
	if crlf.Content != "alpha\n\nbeta" || crlf.StartLine != 1 || crlf.EndLine != 3 || crlf.TotalLines != 3 || crlf.Truncated {
		t.Fatalf("crlf = %+v", crlf)
	}

	// Empty file.
	empty, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_empty"})
	if err != nil {
		t.Fatalf("empty error = %v", err)
	}
	if empty.Content != "" || empty.StartLine != 0 || empty.EndLine != 0 || empty.TotalLines != 0 || empty.Truncated {
		t.Fatalf("empty = %+v", empty)
	}
}

func TestFSBlobReader_ByteBudgetWrappingAndUTF8Safety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	// Line 1 fits, line 2 exceeds byte budget (30 bytes of 3-byte UTF-8 runes), line 3 follows.
	longUTF8 := strings.Repeat("中", 10)
	writeBlobFile(t, dir, "act_utf8.txt", "hi\n"+longUTF8+"\ntail\n")

	reader := tools.NewFSBlobReader(dir, tools.WithBlobDefaultLimit(10), tools.WithBlobMaxBytes(10))

	// Page 1 returns line 1 ("hi") and advertises wrapped long lines + continuation.
	p1, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_utf8", Offset: 1, Limit: 10})
	if err != nil {
		t.Fatalf("p1 error = %v", err)
	}
	if p1.Content != "hi" || p1.StartLine != 1 || p1.EndLine != 1 || p1.TotalLines != 6 || !p1.Truncated || p1.NextOffset != 2 || !p1.WrappedLongLines {
		t.Fatalf("p1 = %+v", p1)
	}

	// Walk the wrapped UTF-8 chunks through the final line without losing a single byte.
	var utf8Parts []string
	offset := p1.NextOffset
	for steps := 0; offset > 0 && steps < 10; steps++ {
		pg, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_utf8", Offset: offset, Limit: 10})
		if err != nil {
			t.Fatalf("offset=%d error = %v", offset, err)
		}
		if !utf8.ValidString(pg.Content) {
			t.Fatalf("offset=%d produced invalid UTF-8: %q", offset, pg.Content)
		}
		if !pg.WrappedLongLines {
			t.Fatalf("offset=%d expected WrappedLongLines=true", offset)
		}
		utf8Parts = append(utf8Parts, pg.Content)
		offset = pg.NextOffset
	}
	if offset != 0 {
		t.Fatalf("expected pagination to terminate cleanly, remaining offset=%d", offset)
	}
	// Chunks 2..5 are the wrapped 30-byte line (9B+9B+9B+3B) and chunk 6 is "tail" (appended after chunk 5 with '\n').
	if got := strings.Join(utf8Parts, ""); got != longUTF8+"\ntail" {
		t.Fatalf("reconstructed wrapped UTF-8 + tail mismatch:\n got: %q\nwant: %q", got, longUTF8+"\ntail")
	}

	// Single-line 60-byte compact JSON is 100% reachable via ReadTool pagination without synthetic newlines.
	singleJSON := `{"a":"1234567890","b":"1234567890","c":"123456789012345678"}`
	if len(singleJSON) != 60 {
		t.Fatalf("test fixture len = %d, want 60", len(singleJSON))
	}
	writeBlobFile(t, dir, "act_single_json.txt", singleJSON)

	rt := tools.NewReadTool(tools.ReadDeps{
		Blobs: tools.NewFSBlobReader(dir, tools.WithBlobDefaultLimit(10), tools.WithBlobMaxBytes(16)),
	})
	var jsonBuf strings.Builder
	offset = 1
	pages := 0
	for pages < 10 {
		pages++
		in, _ := json.Marshal(map[string]any{"path": "blob://act_single_json", "offset": offset, "limit": 10})
		res, err := rt.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, Input: in})
		if err != nil || res.IsError {
			t.Fatalf("single JSON page %d failed: res=%+v err=%v", pages, res, err)
		}
		if res.Metadata["wrapped_long_lines"] != "true" {
			t.Fatalf("page %d missing wrapped_long_lines metadata: %+v", pages, res.Metadata)
		}
		if !strings.Contains(res.Output, "long lines wrapped into byte-bounded chunks") {
			t.Fatalf("page %d header missing wrapped hint:\n%s", pages, res.Output)
		}
		parts := strings.SplitN(res.Output, "\n---\n", 2)
		if len(parts) != 2 {
			t.Fatalf("page %d malformed output:\n%s", pages, res.Output)
		}
		jsonBuf.WriteString(parts[1])
		if res.Metadata["truncated"] != "true" {
			break
		}
		if _, err := fmt.Sscanf(res.Metadata["next_offset"], "%d", &offset); err != nil {
			t.Fatalf("parse next_offset %q: %v", res.Metadata["next_offset"], err)
		}
	}
	if pages != 4 || jsonBuf.String() != singleJSON {
		t.Fatalf("reconstructed single-line JSON: pages=%d got=%q want=%q", pages, jsonBuf.String(), singleJSON)
	}

	// Extreme maxBytes smaller than a single UTF-8 rune still advances cleanly without infinite loop.
	tinyReader := tools.NewFSBlobReader(dir, tools.WithBlobMaxBytes(2))
	writeBlobFile(t, dir, "act_tiny.txt", "中文")
	t1, err := tinyReader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_tiny", Offset: 1, Limit: 1})
	if err != nil || t1.Content != "中" || t1.NextOffset != 2 || !t1.WrappedLongLines {
		t.Fatalf("tiny chunk 1 = (%+v, %v)", t1, err)
	}
	t2, err := tinyReader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_tiny", Offset: 2, Limit: 1})
	if err != nil || t2.Content != "文" || t2.Truncated || t2.NextOffset != 0 {
		t.Fatalf("tiny chunk 2 = (%+v, %v)", t2, err)
	}
}

func TestFSBlobReader_SecurityTraversalAndSymlinkEscape(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	parentDir := t.TempDir()
	blobsDir := filepath.Join(parentDir, "blobs")
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	outsideSecret := filepath.Join(parentDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET_DATA\n"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}
	// Create a symlink inside blobsDir pointing outside the root.
	symlinkPath := filepath.Join(blobsDir, "escape.txt")
	if err := os.Symlink(outsideSecret, symlinkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Create a hidden temp file mimicking core.ActionExecutor's atomic write temp file.
	writeBlobFile(t, blobsDir, ".blob-temp.tmp", "temp content\n")
	// Create a directory named dirblob.txt to verify directory rejection.
	if err := os.Mkdir(filepath.Join(blobsDir, "dirblob.txt"), 0o700); err != nil {
		t.Fatalf("mkdir dirblob.txt: %v", err)
	}

	reader := tools.NewFSBlobReader(blobsDir)

	// Path traversal and hidden files are rejected before hitting the filesystem.
	badIDs := []string{"", "..", ".", "../secret", "sub/act", `.blob-temp`, `.blob-temp.tmp`, `a\b`}
	for _, id := range badIDs {
		if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: id}); !errors.Is(err, tools.ErrInvalidResourceTarget) {
			t.Errorf("ReadBlob(%q) err = %v, want ErrInvalidResourceTarget", id, err)
		}
	}

	// Negative offset/limit rejected.
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_1", Offset: -1}); !errors.Is(err, tools.ErrInvalidResourceTarget) {
		t.Errorf("negative offset err = %v, want ErrInvalidResourceTarget", err)
	}
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_1", Limit: -2}); !errors.Is(err, tools.ErrInvalidResourceTarget) {
		t.Errorf("negative limit err = %v, want ErrInvalidResourceTarget", err)
	}

	// Symlink escaping blobsDir must be blocked by Go 1.24 os.OpenRoot.
	res, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "escape"})
	if err == nil {
		t.Fatalf("ReadBlob(symlink escape) unexpectedly succeeded: %+v", res)
	}
	if strings.Contains(res.Content, "TOP_SECRET_DATA") {
		t.Fatalf("ReadBlob leaked outside symlink content")
	}

	// Directory named <id>.txt must be rejected.
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "dirblob"}); !errors.Is(err, tools.ErrInvalidResourceTarget) {
		t.Fatalf("ReadBlob(dirblob) err = %v, want ErrInvalidResourceTarget", err)
	}
}

func TestFSBlobReader_MissingAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Unconfigured reader.
	if _, err := tools.NewFSBlobReader("").ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_1"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("empty blobsDir err = %v, want ErrCapabilityUnavailable", err)
	}
	var nilReader *tools.FSBlobReader
	if _, err := nilReader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_1"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil reader err = %v, want ErrCapabilityUnavailable", err)
	}

	// Non-existent blobs directory returns ErrNotFound.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := tools.NewFSBlobReader(missingDir).ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_1"}); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("missing dir err = %v, want ErrNotFound", err)
	}

	// Existing directory, missing blob file returns ErrNotFound.
	existingDir := t.TempDir()
	if _, err := tools.NewFSBlobReader(existingDir).ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_missing"}); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("missing file err = %v, want ErrNotFound", err)
	}

	// Cancelled context propagates context.Canceled.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := tools.NewFSBlobReader(existingDir).ReadBlob(canceledCtx, tools.ReadBlobRequest{ActionID: "act_1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}

func TestFSBlobReader_ConcurrentReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&sb, "row-%02d\n", i)
	}
	writeBlobFile(t, dir, "act_concurrent.txt", sb.String())

	reader := tools.NewFSBlobReader(dir)
	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			offset := (idx%4)*10 + 1
			got, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{
				ActionID: "act_concurrent",
				Offset:   offset,
				Limit:    10,
			})
			if err != nil {
				errCh <- err
				return
			}
			wantFirst := fmt.Sprintf("row-%02d", offset)
			if got.StartLine != offset || got.TotalLines != 40 || !strings.HasPrefix(got.Content, wantFirst) {
				errCh <- fmt.Errorf("worker %d got unexpected slice: %+v", idx, got)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestFSBlobReader_ActionExecutorRealBlobRoundtrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	homeDir := t.TempDir()
	dbPath := filepath.Join(homeDir, "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateSession(ctx, store.Session{Title: "blob-roundtrip"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := st.CreateRun(ctx, store.Run{
		SessionID:   sess.ID,
		ToolProfile: string(core.ToolProfileFull),
		Status:      store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// Build a multi-line payload larger than InlineResultLimit so ActionExecutor externalizes it.
	var payloadLines []string
	for i := 1; i <= 12; i++ {
		payloadLines = append(payloadLines, fmt.Sprintf("blob-output-line-%02d: payload content", i))
	}
	fullPayload := strings.Join(payloadLines, "\n")

	reg := core.NewRegistry()
	if err := reg.Register(&staticOutputTool{name: "big_dump", output: fullPayload}); err != nil {
		t.Fatalf("Register big_dump: %v", err)
	}

	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store:             st,
		Tools:             reg,
		InlineResultLimit: 64,
	})
	if err != nil {
		t.Fatalf("NewActionExecutor: %v", err)
	}

	toolUse := model.ContentBlock{
		Type:      model.BlockTypeToolUse,
		ToolUseID: "call_big_1",
		ToolName:  "big_dump",
		ToolInput: json.RawMessage(`{}`),
	}
	prepared, err := exec.PrepareStepActions(ctx, run, 1, []model.ContentBlock{toolUse})
	if err != nil {
		t.Fatalf("PrepareStepActions: %v", err)
	}
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        1,
		Message: store.StoredMessage{
			Role:       model.RoleAssistant,
			Content:    []model.ContentBlock{toolUse},
			StopReason: model.StopReasonToolUse,
		},
		Actions: prepared,
	})
	if err != nil {
		t.Fatalf("CommitAssistantStepActions: %v", err)
	}

	if _, err := exec.ExecuteStepActions(ctx, run, committed); err != nil {
		t.Fatalf("ExecuteStepActions: %v", err)
	}

	actionID := committed[0].ID
	act, err := st.GetAction(ctx, actionID)
	if err != nil {
		t.Fatalf("GetAction: %v", err)
	}
	if act.BlobPath != actionID+".txt" {
		t.Fatalf("expected externalized blob %s.txt, got %+v", actionID, act)
	}

	// Now read the real externalized blob back via ReadTool + FSBlobReader in exactly 3 bounded pages.
	readTool := tools.NewReadTool(tools.ReadDeps{
		Blobs: tools.NewFSBlobReader(filepath.Join(homeDir, "blobs")),
	})

	wantPages := []struct {
		startLine  string
		endLine    string
		truncated  string
		nextOffset string
	}{
		{startLine: "1", endLine: "5", truncated: "true", nextOffset: "6"},
		{startLine: "6", endLine: "10", truncated: "true", nextOffset: "11"},
		{startLine: "11", endLine: "12", truncated: "false", nextOffset: ""},
	}

	var reconstructed []string
	offset := 1
	for pageIdx := 0; pageIdx < len(wantPages)+1; pageIdx++ {
		if pageIdx >= len(wantPages) {
			t.Fatalf("pagination exceeded expected %d pages (next offset=%d)", len(wantPages), offset)
		}
		in, _ := json.Marshal(map[string]any{
			"path":   "blob://" + actionID,
			"offset": offset,
			"limit":  5,
		})
		res, err := readTool.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, SessionID: sess.ID, Input: in})
		if err != nil {
			t.Fatalf("read blob offset=%d err = %v", offset, err)
		}
		if res.IsError {
			t.Fatalf("read blob offset=%d returned error result: %s", offset, res.Output)
		}
		wp := wantPages[pageIdx]
		if res.Metadata["start_line"] != wp.startLine || res.Metadata["end_line"] != wp.endLine ||
			res.Metadata["total_lines"] != "12" || res.Metadata["truncated"] != wp.truncated ||
			res.Metadata["next_offset"] != wp.nextOffset {
			t.Fatalf("page %d metadata = %+v, want %+v", pageIdx+1, res.Metadata, wp)
		}
		parts := strings.SplitN(res.Output, "\n---\n", 2)
		if len(parts) != 2 {
			t.Fatalf("unexpected read output format: %q", res.Output)
		}
		reconstructed = append(reconstructed, parts[1])
		if res.Metadata["truncated"] != "true" {
			if pageIdx != len(wantPages)-1 {
				t.Fatalf("stopped early at page %d, want %d pages", pageIdx+1, len(wantPages))
			}
			break
		}
		if _, err := fmt.Sscanf(res.Metadata["next_offset"], "%d", &offset); err != nil {
			t.Fatalf("parse next_offset %q: %v", res.Metadata["next_offset"], err)
		}
	}

	if got := strings.Join(reconstructed, "\n"); got != fullPayload {
		t.Fatalf("reconstructed blob mismatch:\n got: %q\nwant: %q", got, fullPayload)
	}
}

type staticOutputTool struct {
	name   string
	output string
}

func (s *staticOutputTool) Name() string                { return s.name }
func (s *staticOutputTool) Description() string         { return "emits static output for blob test" }
func (s *staticOutputTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (s *staticOutputTool) SideEffect() core.SideEffect { return core.SideEffectReadOnly }
func (s *staticOutputTool) Execute(context.Context, core.Call) (core.Result, error) {
	return core.Result{Output: s.output}, nil
}

func writeBlobFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestUnifiedBlobReader_InlineDBExternalFSAndMissingLocal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	blobsDir := filepath.Join(tmp, "blobs")
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(ctx, store.Session{Title: "UnifiedBlob"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}

	inlinePayload := "alpha\nbeta\ngamma\ndelta\nepsilon"
	largeLines := make([]string, 900)
	for i := range largeLines {
		largeLines[i] = fmt.Sprintf("large-line-%04d: %s", i+1, strings.Repeat("x", 80))
	}
	largePayload := strings.Join(largeLines, "\n")
	if len(largePayload) < core.DefaultInlineActionResultBytes {
		t.Fatalf("largePayload len = %d, want >= %d", len(largePayload), core.DefaultInlineActionResultBytes)
	}

	reg := core.NewRegistry()
	if err := reg.Register(
		&staticOutputTool{name: "small_tool", output: inlinePayload},
		&staticOutputTool{name: "large_tool", output: largePayload},
		&staticOutputTool{name: "missing_tool", output: largePayload},
	); err != nil {
		t.Fatal(err)
	}
	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store: st, Tools: reg, BlobsDir: blobsDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	toolUses := []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_small", ToolName: "small_tool", ToolInput: json.RawMessage(`{}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_large", ToolName: "large_tool", ToolInput: json.RawMessage(`{}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_missing", ToolName: "missing_tool", ToolInput: json.RawMessage(`{}`)},
	}
	prepared, err := exec.PrepareStepActions(ctx, run, 1, toolUses)
	if err != nil {
		t.Fatal(err)
	}
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses},
		Actions: prepared,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.ExecuteStepActions(ctx, run, committed); err != nil {
		t.Fatal(err)
	}

	smallAct, err := st.GetAction(ctx, committed[0].ID)
	if err != nil || smallAct.BlobPath != "" || smallAct.ResultContent != inlinePayload {
		t.Fatalf("small action = (%+v, %v), want inline result_content without blob_path", smallAct, err)
	}
	largeAct, err := st.GetAction(ctx, committed[1].ID)
	if err != nil || largeAct.BlobPath == "" {
		t.Fatalf("large action = (%+v, %v), want non-empty blob_path", largeAct, err)
	}
	missingAct, err := st.GetAction(ctx, committed[2].ID)
	if err != nil || missingAct.BlobPath == "" {
		t.Fatalf("missing action = (%+v, %v), want non-empty blob_path", missingAct, err)
	}
	// Simulate cross-device sync or local cleanup: remove the local blob file while DB keeps blob_path.
	if err := os.Remove(filepath.Join(blobsDir, missingAct.BlobPath)); err != nil {
		t.Fatalf("remove blob file: %v", err)
	}

	reader := tools.NewUnifiedBlobReader(st, blobsDir, tools.WithBlobDefaultLimit(2))

	// 1. <= 64 KiB inline action read from DB with offset/limit pagination from owning session.
	p1, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: smallAct.ID, Offset: 1, Limit: 2})
	if err != nil {
		t.Fatalf("inline page 1 err = %v", err)
	}
	if p1.Content != "alpha\nbeta" || p1.StartLine != 1 || p1.EndLine != 2 || p1.TotalLines != 5 || !p1.Truncated || p1.NextOffset != 3 || p1.TotalBytes != int64(len(inlinePayload)) {
		t.Fatalf("inline page 1 = %+v", p1)
	}
	p2, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: smallAct.ID, Offset: p1.NextOffset, Limit: 10})
	if err != nil {
		t.Fatalf("inline page 2 err = %v", err)
	}
	if p2.Content != "gamma\ndelta\nepsilon" || p2.StartLine != 3 || p2.EndLine != 5 || p2.Truncated || p2.NextOffset != 0 {
		t.Fatalf("inline page 2 = %+v", p2)
	}

	// 2. > 64 KiB externalized action read from <blobsDir>/<action_id>.txt with pagination.
	lp1, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: largeAct.ID, Offset: 10, Limit: 3})
	if err != nil {
		t.Fatalf("externalized page err = %v", err)
	}
	wantSlice := strings.Join(largeLines[9:12], "\n")
	if lp1.Content != wantSlice || lp1.StartLine != 10 || lp1.EndLine != 12 || lp1.TotalLines != len(largeLines) || !lp1.Truncated || lp1.NextOffset != 13 {
		t.Fatalf("externalized page = %+v", lp1)
	}

	// 3. DB has blob_path != "" but local file missing -> clear "原文仅存于原执行设备" error.
	_, err = reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: missingAct.ID})
	if !errors.Is(err, tools.ErrBlobMissingLocally) || !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("missing local blob err = %v, want ErrBlobMissingLocally & ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "原文仅存于原执行设备") {
		t.Fatalf("missing local blob message = %q, want substring 原文仅存于原执行设备", err.Error())
	}

	// 4. ReadTool surfaces the structured "原文仅存于原执行设备" message with error_code=blob_missing_locally.
	readTool := tools.NewReadTool(tools.ReadDeps{Blobs: reader})
	missingIn, _ := json.Marshal(map[string]any{"path": "blob://" + missingAct.ID})
	toolRes, err := readTool.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, SessionID: sess.ID, Input: missingIn})
	if err != nil {
		t.Fatalf("ReadTool.Execute err = %v", err)
	}
	if !toolRes.IsError || toolRes.Metadata["error_code"] != "blob_missing_locally" || !strings.Contains(toolRes.Output, "原文仅存于原执行设备") {
		t.Fatalf("ReadTool missing blob result = %+v", toolRes)
	}

	// 5. Fallback to FSBlobReader for standalone file not in DB; unknown ID returns ErrNotFound.
	writeBlobFile(t, blobsDir, "act_standalone.txt", "solo1\nsolo2\n")
	solo, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_standalone", Offset: 1, Limit: 5})
	if err != nil || solo.Content != "solo1\nsolo2" {
		t.Fatalf("standalone fallback = (%+v, %v)", solo, err)
	}
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_does_not_exist"}); !errors.Is(err, tools.ErrNotFound) || errors.Is(err, tools.ErrBlobMissingLocally) {
		t.Fatalf("nonexistent blob err = %v, want plain ErrNotFound", err)
	}
}

func TestUnifiedBlobReader_SessionIsolationForkAndHandoffBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	blobsDir := filepath.Join(tmp, "blobs")
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	parent, err := st.CreateSession(ctx, store.Session{Title: "Parent"})
	if err != nil {
		t.Fatal(err)
	}
	// seq=1: initial user prompt
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: parent.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "turn 1"}},
	}); err != nil {
		t.Fatal(err)
	}

	run, err := st.CreateRun(ctx, store.Run{SessionID: parent.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}

	inlineOut := "secret-inline-output"
	extOut := strings.Repeat("Z", core.DefaultInlineActionResultBytes+256)
	reg := core.NewRegistry()
	if err := reg.Register(
		&staticOutputTool{name: "inline_t", output: inlineOut},
		&staticOutputTool{name: "ext_t", output: extOut},
	); err != nil {
		t.Fatal(err)
	}
	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store: st, Tools: reg, BlobsDir: blobsDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	toolUses := []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_in", ToolName: "inline_t", ToolInput: json.RawMessage(`{}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_ex", ToolName: "ext_t", ToolInput: json.RawMessage(`{}`)},
	}
	prepared, err := exec.PrepareStepActions(ctx, run, 1, toolUses)
	if err != nil {
		t.Fatal(err)
	}
	// seq=2: assistant tool_use
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses},
		Actions: prepared,
	})
	if err != nil {
		t.Fatal(err)
	}
	resultBlocks, err := exec.ExecuteStepActions(ctx, run, committed)
	if err != nil {
		t.Fatal(err)
	}
	// seq=3: paired tool_result so seq=3 is a safe fork boundary.
	step1 := 1
	if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{{
			SessionID: parent.ID, RunID: run.ID, StepNo: 1,
			Role: model.RoleToolResult, Content: resultBlocks,
		}},
		ToStatus:   store.RunStatusCompleted,
		StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	inlineID := committed[0].ID
	extID := committed[1].ID

	// Create forked children, handoff children, and an unrelated session.
	forkBefore, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: parent.ID, UpToSeq: 1})
	if err != nil {
		t.Fatalf("ForkSession(1): %v", err)
	}
	forkAfter, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: parent.ID, UpToSeq: 3})
	if err != nil {
		t.Fatalf("ForkSession(3): %v", err)
	}
	grandChildBefore, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: forkAfter.ID, UpToSeq: 1})
	if err != nil {
		t.Fatalf("ForkSession(grandChild 1): %v", err)
	}
	grandChildAfter, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: forkAfter.ID, UpToSeq: 3})
	if err != nil {
		t.Fatalf("ForkSession(grandChild 3): %v", err)
	}
	emptyFork, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: parent.ID, UpToSeq: 0})
	if err != nil {
		t.Fatalf("ForkSession(0): %v", err)
	}
	handoffAllowed, err := st.CreateSession(ctx, store.Session{
		Title:           "HandoffAllowed",
		ParentSessionID: parent.ID,
		ForkedUpToSeq:   0,
		Metadata:        json.RawMessage(fmt.Sprintf(`{"handoff_parent_session_id":%q,"handoff_up_to_seq":3}`, parent.ID)),
	})
	if err != nil {
		t.Fatal(err)
	}
	handoffBefore, err := st.CreateSession(ctx, store.Session{
		Title:           "HandoffBefore",
		ParentSessionID: parent.ID,
		ForkedUpToSeq:   0,
		Metadata:        json.RawMessage(fmt.Sprintf(`{"handoff_parent_session_id":%q,"handoff_up_to_seq":1}`, parent.ID)),
	})
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := st.CreateSession(ctx, store.Session{Title: "Unrelated"})
	if err != nil {
		t.Fatal(err)
	}

	// Standalone file on disk not registered in SQLite must NOT be readable by a session-scoped caller.
	writeBlobFile(t, blobsDir, "act_orphan_disk.txt", "orphan-secret\n")

	reader := tools.NewUnifiedBlobReader(st, blobsDir)

	allowedSessions := []struct {
		name string
		id   string
	}{
		{"parent", parent.ID},
		{"fork_after_seq3", forkAfter.ID},
		{"grandchild_after_seq3", grandChildAfter.ID},
		{"handoff_up_to_3", handoffAllowed.ID},
	}
	for _, sc := range allowedSessions {
		for _, actID := range []string{inlineID, extID} {
			res, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sc.id, ActionID: actID, Offset: 1, Limit: 5})
			if err != nil {
				t.Fatalf("allowed reader %s failed to read %s: %v", sc.name, actID, err)
			}
			if res.TotalBytes == 0 {
				t.Fatalf("allowed reader %s got empty result for %s", sc.name, actID)
			}
		}
	}

	deniedSessions := []struct {
		name string
		id   string
	}{
		{"fork_before_seq1", forkBefore.ID},
		{"grandchild_before_seq1", grandChildBefore.ID},
		{"empty_fork_seq0", emptyFork.ID},
		{"handoff_before_seq1", handoffBefore.ID},
		{"unrelated", unrelated.ID},
		{"nonexistent_session", "ses_000000000000000000000000"},
	}
	for _, sc := range deniedSessions {
		for _, actID := range []string{inlineID, extID, "act_orphan_disk"} {
			if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sc.id, ActionID: actID, Offset: 1, Limit: 5}); !errors.Is(err, tools.ErrNotFound) {
				t.Fatalf("denied reader %s reading %s err = %v, want ErrNotFound", sc.name, actID, err)
			}
		}
	}
}

func TestUnifiedBlobReader_RejectsNonTerminalUnknownResolvedAndBlockedActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	blobsDir := filepath.Join(tmp, "blobs")
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(ctx, store.Session{Title: "StateGuard"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}

	toolUses := []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_unk", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"deploy"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_blk", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"rm -rf"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_pnd", ToolName: "read", ToolInput: json.RawMessage(`{"path":"a.txt"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_blk_ext", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"huge-deny"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_unk_ext", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"huge-unk"}`)},
	}
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses},
		Actions: []store.Action{
			{ToolUseID: "tu_unk", ToolName: "bash", SideEffect: true, ArgsJSON: json.RawMessage(`{"command":"deploy"}`)},
			{ToolUseID: "tu_blk", ToolName: "bash", SideEffect: true, ArgsJSON: json.RawMessage(`{"command":"rm -rf"}`)},
			{ToolUseID: "tu_pnd", ToolName: "read", SideEffect: false, ArgsJSON: json.RawMessage(`{"path":"a.txt"}`)},
			{ToolUseID: "tu_blk_ext", ToolName: "bash", SideEffect: true, ArgsJSON: json.RawMessage(`{"command":"huge-deny"}`)},
			{ToolUseID: "tu_unk_ext", ToolName: "bash", SideEffect: true, ArgsJSON: json.RawMessage(`{"command":"huge-unk"}`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Transition action 0: pending -> running -> UNKNOWN (with crash recovery error_message).
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: committed[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: committed[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateUnknown,
		ErrorMessage: "interrupted during crash; side effects unknown", ResultIsError: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Transition action 1: pending -> BLOCKED (inline policy denied).
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: committed[1].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateBlocked,
		ErrorMessage: "blocked by policy", ResultIsError: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Transition action 3: pending -> BLOCKED with externalized >64 KiB BlobPath (must still be rejected).
	writeBlobFile(t, blobsDir, committed[3].ID+".txt", strings.Repeat("d", core.DefaultInlineActionResultBytes+128))
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: committed[3].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateBlocked,
		ErrorMessage: "huge policy deny", BlobPath: committed[3].ID + ".txt", ResultIsError: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Transition action 4: UNKNOWN with BlobPath -> manually resolved ACCEPTED (must still be rejected).
	writeBlobFile(t, blobsDir, committed[4].ID+".txt", strings.Repeat("u", core.DefaultInlineActionResultBytes+128))
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: committed[4].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: committed[4].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateUnknown,
		ErrorMessage: "interrupted with partial blob", BlobPath: committed[4].ID + ".txt", ResultIsError: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
		ActionID: committed[4].ID, Decision: store.UnknownActionDecisionAccepted, Note: "manual ok",
	}); err != nil {
		t.Fatal(err)
	}

	reader := tools.NewUnifiedBlobReader(st, blobsDir)
	readTool := tools.NewReadTool(tools.ReadDeps{Blobs: reader})

	// 1. UNKNOWN action must be rejected with ErrBlobUnavailable (never return crash diagnostic as blob).
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: committed[0].ID}); !errors.Is(err, tools.ErrBlobUnavailable) {
		t.Fatalf("UNKNOWN action ReadBlob err = %v, want ErrBlobUnavailable", err)
	}

	// 2. After manual ResolveUnknownAction(accepted, note), it STILL has no original tool output and must stay rejected.
	if _, err := st.ResolveUnknownAction(ctx, store.ResolveUnknownActionParams{
		ActionID: committed[0].ID,
		Decision: store.UnknownActionDecisionAccepted,
		Note:     "operator verified deploy succeeded",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: committed[0].ID}); !errors.Is(err, tools.ErrBlobUnavailable) {
		t.Fatalf("manually resolved UNKNOWN action ReadBlob err = %v, want ErrBlobUnavailable", err)
	}

	// 3. BLOCKED (both inline and externalized), pending, and externalized manually-resolved UNKNOWN must all be rejected.
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"inline_blocked", committed[1].ID},
		{"pending", committed[2].ID},
		{"externalized_blocked", committed[3].ID},
		{"externalized_resolved_unknown", committed[4].ID},
	} {
		if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: tc.id}); !errors.Is(err, tools.ErrBlobUnavailable) {
			t.Fatalf("%s ReadBlob err = %v, want ErrBlobUnavailable", tc.name, err)
		}
	}

	// 4. ReadTool surfaces error_code=blob_unavailable.
	rawIn, _ := json.Marshal(map[string]any{"path": "blob://" + committed[0].ID})
	res, err := readTool.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, SessionID: sess.ID, Input: rawIn})
	if err != nil {
		t.Fatalf("ReadTool.Execute: %v", err)
	}
	if !res.IsError || res.Metadata["error_code"] != "blob_unavailable" {
		t.Fatalf("ReadTool unavailable result = %+v, want error_code=blob_unavailable", res)
	}
}

func TestUnifiedBlobReader_Exact64KiBThresholdBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	blobsDir := filepath.Join(tmp, "blobs")
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(ctx, store.Session{Title: "Boundary64KiB"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}

	exact64KiB := strings.Repeat("a", core.DefaultInlineActionResultBytes)  // 65536 bytes -> inline
	over64KiB := strings.Repeat("b", core.DefaultInlineActionResultBytes+1) // 65537 bytes -> externalized
	reg := core.NewRegistry()
	if err := reg.Register(
		&staticOutputTool{name: "exact_64k", output: exact64KiB},
		&staticOutputTool{name: "over_64k", output: over64KiB},
	); err != nil {
		t.Fatal(err)
	}
	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store: st, Tools: reg, BlobsDir: blobsDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	toolUses := []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_65536", ToolName: "exact_64k", ToolInput: json.RawMessage(`{}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "tu_65537", ToolName: "over_64k", ToolInput: json.RawMessage(`{}`)},
	}
	prepared, err := exec.PrepareStepActions(ctx, run, 1, toolUses)
	if err != nil {
		t.Fatal(err)
	}
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: toolUses},
		Actions: prepared,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.ExecuteStepActions(ctx, run, committed); err != nil {
		t.Fatal(err)
	}

	actExact, err := st.GetAction(ctx, committed[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if actExact.BlobPath != "" || len(actExact.ResultContent) != 65536 {
		t.Fatalf("65536B action = (blob_path=%q, len=%d), want inline without blob_path", actExact.BlobPath, len(actExact.ResultContent))
	}

	actOver, err := st.GetAction(ctx, committed[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if actOver.BlobPath == "" || actOver.ResultContent != "" {
		t.Fatalf("65537B action = (blob_path=%q, len=%d), want externalized blob_path with empty ResultContent", actOver.BlobPath, len(actOver.ResultContent))
	}

	reader := tools.NewUnifiedBlobReader(st, blobsDir)
	resExact, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: actExact.ID, Offset: 1, Limit: 5})
	if err != nil || resExact.TotalBytes != 65536 {
		t.Fatalf("ReadBlob(65536B) = (%+v, %v), want TotalBytes=65536", resExact, err)
	}
	resOver, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: sess.ID, ActionID: actOver.ID, Offset: 1, Limit: 5})
	if err != nil || resOver.TotalBytes != 65537 {
		t.Fatalf("ReadBlob(65537B) = (%+v, %v), want TotalBytes=65537", resOver, err)
	}
}

func TestUnifiedBlobReader_HandoffMultiHopAndEmptyForkIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	blobsDir := filepath.Join(tmp, "blobs")
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg := core.NewRegistry()
	if err := reg.Register(
		&staticOutputTool{name: "early_t", output: "early-s1-evidence"},
		&staticOutputTool{name: "late_t", output: "late-s1-secret"},
		&staticOutputTool{name: "s2_t", output: "s2-evidence"},
	); err != nil {
		t.Fatal(err)
	}
	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store: st, Tools: reg, BlobsDir: blobsDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Helper to run one tool step inside a session and commit its paired tool_result.
	runOneToolStep := func(sessID, toolName, toolUseID string) string {
		t.Helper()
		run, err := st.CreateRun(ctx, store.Run{SessionID: sessID, Status: store.RunStatusQueued})
		if err != nil {
			t.Fatal(err)
		}
		run, err = st.AcquireRunLease(ctx, run.ID, run.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		tu := []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: toolUseID, ToolName: toolName, ToolInput: json.RawMessage(`{}`)}}
		prep, err := exec.PrepareStepActions(ctx, run, 1, tu)
		if err != nil {
			t.Fatal(err)
		}
		_, comm, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
			Message: store.StoredMessage{Role: model.RoleAssistant, StopReason: model.StopReasonToolUse, Content: tu},
			Actions: prep,
		})
		if err != nil {
			t.Fatal(err)
		}
		blks, err := exec.ExecuteStepActions(ctx, run, comm)
		if err != nil {
			t.Fatal(err)
		}
		step1 := 1
		if _, err := st.CommitRunStep(ctx, store.CommitRunStepParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: &step1,
			Messages: []store.StoredMessage{{
				SessionID: sessID, RunID: run.ID, StepNo: 1,
				Role: model.RoleToolResult, Content: blks,
			}},
			ToStatus:   store.RunStatusCompleted,
			StopReason: model.StopReasonStop,
		}); err != nil {
			t.Fatal(err)
		}
		return comm[0].ID
	}

	// S1: pad seq=1..4, produce act_early at seq=5 (tool_result seq=6), pad seq=7, produce act_late at seq=8 (tool_result seq=9).
	s1, err := st.CreateSession(ctx, store.Session{Title: "S1"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: s1.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: fmt.Sprintf("pad-%d", i)}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	actEarly := runOneToolStep(s1.ID, "early_t", "tu_early") // seq=5..6
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: s1.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "pad-7"}},
	}); err != nil {
		t.Fatal(err)
	}
	actLate := runOneToolStep(s1.ID, "late_t", "tu_late") // seq=8..9

	// S2: /handoff from S1 at seq=6 (coordinate space resets: S2 seq=1 is handoff summary, seq=2..3 is act_s2).
	s2, err := st.CreateSession(ctx, store.Session{
		Title:           "S2-Handoff",
		ParentSessionID: s1.ID,
		ForkedUpToSeq:   0,
		Metadata:        json.RawMessage(fmt.Sprintf(`{"handoff_parent_session_id":%q,"handoff_up_to_seq":6}`, s1.ID)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: s2.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "handoff summary referencing blob://" + actEarly}},
	}); err != nil {
		t.Fatal(err)
	}
	actS2 := runOneToolStep(s2.ID, "s2_t", "tu_s2") // S2 seq=2..3

	// Fork S3_keep (UpToSeq: 3) and S3_empty (UpToSeq: 0, which copies S2.Metadata verbatim).
	s3Keep, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: s2.ID, UpToSeq: 3})
	if err != nil {
		t.Fatalf("ForkSession(S2, 3): %v", err)
	}
	s3Empty, err := st.ForkSession(ctx, store.ForkSessionParams{SourceSessionID: s2.ID, UpToSeq: 0})
	if err != nil {
		t.Fatalf("ForkSession(S2, 0): %v", err)
	}

	reader := tools.NewUnifiedBlobReader(st, blobsDir)

	// S3_keep (fork seq=3 in S2 -> handoff seq=6 in S1):
	// - act_early (S1 seq=5 <= 6) MUST succeed despite S3's ForkedUpToSeq=3 < 5.
	resEarly, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: s3Keep.ID, ActionID: actEarly})
	if err != nil || resEarly.Content != "early-s1-evidence" {
		t.Fatalf("S3_keep ReadBlob(act_early) = (%+v, %v), want early-s1-evidence", resEarly, err)
	}
	// - act_s2 (S2 seq=2 <= 3) MUST succeed.
	resS2, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: s3Keep.ID, ActionID: actS2})
	if err != nil || resS2.Content != "s2-evidence" {
		t.Fatalf("S3_keep ReadBlob(act_s2) = (%+v, %v), want s2-evidence", resS2, err)
	}
	// - act_late (S1 seq=8 > 6) MUST be denied.
	if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: s3Keep.ID, ActionID: actLate}); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("S3_keep ReadBlob(act_late) err = %v, want ErrNotFound", err)
	}

	// S3_empty (UpToSeq: 0): even though ForkSession copied S2's handoff metadata, handoff_parent_session_id (S1) != S3_empty.ParentSessionID (S2).
	// Both act_early and act_s2 MUST be denied (fail-closed).
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"act_early", actEarly},
		{"act_late", actLate},
		{"act_s2", actS2},
	} {
		if _, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{SessionID: s3Empty.ID, ActionID: tc.id}); !errors.Is(err, tools.ErrNotFound) {
			t.Fatalf("S3_empty ReadBlob(%s) err = %v, want ErrNotFound", tc.name, err)
		}
	}
}
