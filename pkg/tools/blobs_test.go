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

func TestFSBlobReader_ByteBudgetAndUTF8Safety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	// Line 1 fits, line 2 exceeds remaining byte budget, line 3 follows.
	longUTF8 := strings.Repeat("中", 10) // 30 bytes
	writeBlobFile(t, dir, "act_utf8.txt", "hi\n"+longUTF8+"\ntail\n")

	// maxBytes=10: first page collects line 1 ("hi") and stops before line 2.
	reader := tools.NewFSBlobReader(dir, tools.WithBlobDefaultLimit(10), tools.WithBlobMaxBytes(10))
	p1, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_utf8", Offset: 1, Limit: 10})
	if err != nil {
		t.Fatalf("p1 error = %v", err)
	}
	if p1.Content != "hi" || p1.StartLine != 1 || p1.EndLine != 1 || p1.TotalLines != 3 || !p1.Truncated || p1.NextOffset != 2 {
		t.Fatalf("p1 = %+v", p1)
	}

	// Starting on line 2 (30 bytes > maxBytes=10): truncates on a valid UTF-8 rune boundary (9 bytes = 3 runes).
	p2, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_utf8", Offset: 2, Limit: 10})
	if err != nil {
		t.Fatalf("p2 error = %v", err)
	}
	if !utf8.ValidString(p2.Content) {
		t.Fatalf("p2.Content is invalid UTF-8: %q", p2.Content)
	}
	if p2.Content != "中中中" || p2.StartLine != 2 || p2.EndLine != 2 || p2.TotalLines != 3 || !p2.Truncated || p2.NextOffset != 3 {
		t.Fatalf("p2 = %+v", p2)
	}

	// Page 3 reads the remaining line cleanly.
	p3, err := reader.ReadBlob(ctx, tools.ReadBlobRequest{ActionID: "act_utf8", Offset: 3, Limit: 10})
	if err != nil {
		t.Fatalf("p3 error = %v", err)
	}
	if p3.Content != "tail" || p3.StartLine != 3 || p3.EndLine != 3 || p3.Truncated {
		t.Fatalf("p3 = %+v", p3)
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

	// Now read the real externalized blob back via ReadTool + FSBlobReader in two pages.
	readTool := tools.NewReadTool(tools.ReadDeps{
		Blobs: tools.NewFSBlobReader(filepath.Join(homeDir, "blobs")),
	})

	var reconstructed []string
	offset := 1
	for {
		in, _ := json.Marshal(map[string]any{
			"path":   "blob://" + actionID,
			"offset": offset,
			"limit":  5,
		})
		res, err := readTool.Execute(ctx, core.Call{ToolName: tools.ToolNameRead, Input: in})
		if err != nil {
			t.Fatalf("read blob offset=%d err = %v", offset, err)
		}
		if res.IsError {
			t.Fatalf("read blob offset=%d returned error result: %s", offset, res.Output)
		}
		parts := strings.SplitN(res.Output, "\n---\n", 2)
		if len(parts) != 2 {
			t.Fatalf("unexpected read output format: %q", res.Output)
		}
		reconstructed = append(reconstructed, parts[1])
		if res.Metadata["truncated"] != "true" {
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
