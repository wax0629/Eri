package tools_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/tools"
)

func TestStandardTools_RegistryProfileAndResolveCallMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	reg := core.NewRegistry()
	readTool := tools.NewReadTool(tools.ReadDeps{})
	writeTool := tools.NewWriteTool(nil)
	editTool := tools.NewEditTool(nil)

	if err := reg.Register(writeTool, readTool, editTool); err != nil {
		t.Fatalf("Registry.Register(read, write, edit) error = %v", err)
	}

	// Lexicographical stability (Issue #5 §3.2 #5 Layer 1 prefix determinism).
	wantAll := []string{"edit", "read", "write"}
	if got := reg.Names(); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("Registry.Names() = %v, want %v", got, wantAll)
	}

	// ToolProfileFull exposes all 3 standard tools.
	fullDefs, err := reg.Filter(core.ToolProfileFull)
	if err != nil {
		t.Fatalf("Filter(full) error = %v", err)
	}
	if names := defNames(fullDefs); !reflect.DeepEqual(names, wantAll) {
		t.Fatalf("Filter(full) = %v, want %v", names, wantAll)
	}

	// ToolProfileReadOnly exposes only read and excludes write/edit.
	roDefs, err := reg.Filter(core.ToolProfileReadOnly)
	if err != nil {
		t.Fatalf("Filter(readonly) error = %v", err)
	}
	if names := defNames(roDefs); !reflect.DeepEqual(names, []string{"read"}) {
		t.Fatalf("Filter(readonly) = %v, want [read]", names)
	}

	// ToolProfileDream also blocks arbitrary workspace write/edit while exposing read.
	dreamDefs, err := reg.Filter(core.ToolProfileDream)
	if err != nil {
		t.Fatalf("Filter(dream) error = %v", err)
	}
	if names := defNames(dreamDefs); !reflect.DeepEqual(names, []string{"read"}) {
		t.Fatalf("Filter(dream) = %v, want [read]", names)
	}

	// ResolveCallMetadata validates canonical ResolvedTarget and SideEffect for all 3 tools.
	readMeta, err := core.ResolveCallMetadata(ctx, readTool, core.Call{
		ToolName: tools.ToolNameRead,
		Input:    json.RawMessage(`{"path":"pkg/tools/read.go"}`),
	})
	if err != nil || readMeta != (core.CallMetadata{ResolvedTarget: "workspace:pkg/tools/read.go", SideEffect: core.SideEffectReadOnly}) {
		t.Fatalf("read ResolveCallMetadata = (%+v, %v)", readMeta, err)
	}
	writeMeta, err := core.ResolveCallMetadata(ctx, writeTool, core.Call{
		ToolName: tools.ToolNameWrite,
		Input:    json.RawMessage(`{"path":"pkg/tools/new.go","content":"ok"}`),
	})
	if err != nil || writeMeta != (core.CallMetadata{ResolvedTarget: "workspace:pkg/tools/new.go", SideEffect: core.SideEffectMutating}) {
		t.Fatalf("write ResolveCallMetadata = (%+v, %v)", writeMeta, err)
	}
	editMeta, err := core.ResolveCallMetadata(ctx, editTool, core.Call{
		ToolName: tools.ToolNameEdit,
		Input:    json.RawMessage(`{"path":"pkg/tools/new.go","old_text":"ok","new_text":"done"}`),
	})
	if err != nil || editMeta != (core.CallMetadata{ResolvedTarget: "workspace:pkg/tools/new.go", SideEffect: core.SideEffectMutating}) {
		t.Fatalf("edit ResolveCallMetadata = (%+v, %v)", editMeta, err)
	}
}

func TestStandardTools_ActionExecutorPolicyAndConcurrencyIntegration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	homeDir := t.TempDir()
	blobsDir := filepath.Join(homeDir, "blobs")
	writeBlobFile(t, blobsDir, "act_seed.txt", "seed-line-1\nseed-line-2\n")

	st, err := store.Open(filepath.Join(homeDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateSession(ctx, store.Session{Title: "tools-integration"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	memFS := newInMemoryWorkspace(map[string]string{
		"README.md":   "hello workspace\n",
		"src/main.go": "package main\nconst msg = \"old\"\n",
	})
	memKnowledge := newInMemoryWorkspace(map[string]string{
		"global/MEMORY.md": "# Global\npref=old\n",
	})
	var trusted atomic.Bool

	// Mimics pkg/modules/workspace PolicyHook (#138) matching the canonical "workspace:" prefix.
	workspacePolicy := core.PolicyHookFunc(func(_ context.Context, req core.PolicyRequest) (core.PolicyDecision, error) {
		if strings.HasPrefix(req.ResolvedTarget, tools.TargetPrefixWorkspace) && !trusted.Load() {
			return core.DenyDecision("workspace is not trusted"), nil
		}
		return core.AllowDecision(), nil
	})

	reg := core.NewRegistry()
	if err := reg.Register(
		tools.NewReadTool(tools.ReadDeps{
			Files:     memFS,
			Blobs:     tools.NewFSBlobReader(blobsDir),
			Knowledge: memKnowledge,
		}),
		tools.NewWriteToolWithDeps(tools.WriteDeps{Files: memFS, Knowledge: memKnowledge}),
		tools.NewEditToolWithDeps(tools.EditDeps{Files: memFS, Knowledge: memKnowledge}),
	); err != nil {
		t.Fatalf("Register: %v", err)
	}

	exec, err := core.NewActionExecutor(core.ActionExecutorConfig{
		Store:    st,
		Tools:    reg,
		Policies: core.NewPolicyChain(workspacePolicy),
	})
	if err != nil {
		t.Fatalf("NewActionExecutor: %v", err)
	}

	// 1) ReadOnly profile blocks write/edit while allowing blob read even before workspace trust.
	roRun, err := st.CreateRun(ctx, store.Run{
		SessionID:   sess.ID,
		ToolProfile: string(core.ToolProfileReadOnly),
		Status:      store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun(readonly): %v", err)
	}
	roResults := executeTestStep(ctx, t, st, exec, roRun, 1, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_blob", ToolName: "read", ToolInput: json.RawMessage(`{"path":"blob://act_seed"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_untrusted_read", ToolName: "read", ToolInput: json.RawMessage(`{"path":"README.md"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_ro_write", ToolName: "write", ToolInput: json.RawMessage(`{"path":"x.go","content":"hi"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_ro_edit", ToolName: "edit", ToolInput: json.RawMessage(`{"path":"src/main.go","old_text":"old","new_text":"new"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_ro_mem_read", ToolName: "read", ToolInput: json.RawMessage(`{"path":"memory://global/MEMORY.md"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_ro_mem_write", ToolName: "write", ToolInput: json.RawMessage(`{"path":"memory://global/new.md","content":"x"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_ro_mem_edit", ToolName: "edit", ToolInput: json.RawMessage(`{"path":"memory://global/MEMORY.md","old_text":"old","new_text":"new"}`)},
	})
	if roResults[0].IsError || !strings.Contains(roResults[0].ToolOutput, "seed-line-1") {
		t.Fatalf("blob read under readonly failed: %+v", roResults[0])
	}
	if !roResults[1].IsError || !strings.Contains(roResults[1].ToolOutput, "workspace is not trusted") {
		t.Fatalf("untrusted workspace read should be denied: %+v", roResults[1])
	}
	if !roResults[2].IsError || !strings.Contains(roResults[2].ToolOutput, "not allowed under profile") {
		t.Fatalf("write under readonly should be denied: %+v", roResults[2])
	}
	if !roResults[3].IsError || !strings.Contains(roResults[3].ToolOutput, "not allowed under profile") {
		t.Fatalf("edit under readonly should be denied: %+v", roResults[3])
	}
	if roResults[4].IsError || !strings.Contains(roResults[4].ToolOutput, "pref=old") {
		t.Fatalf("memory read under readonly failed: %+v", roResults[4])
	}
	if gotSess := memKnowledge.lastSession(); gotSess != sess.ID {
		t.Fatalf("memory read SessionID = %q, want %q", gotSess, sess.ID)
	}
	if !roResults[5].IsError || !strings.Contains(roResults[5].ToolOutput, "not allowed under profile") {
		t.Fatalf("memory write under readonly should be denied: %+v", roResults[5])
	}
	if !roResults[6].IsError || !strings.Contains(roResults[6].ToolOutput, "not allowed under profile") {
		t.Fatalf("memory edit under readonly should be denied: %+v", roResults[6])
	}
	if memFS.writes.Load() != 0 || memFS.edits.Load() != 0 || memKnowledge.writes.Load() != 0 || memKnowledge.edits.Load() != 0 {
		t.Fatalf("blocked mutating tools should never call backend: fs(%d,%d) mem(%d,%d)", memFS.writes.Load(), memFS.edits.Load(), memKnowledge.writes.Load(), memKnowledge.edits.Load())
	}

	// 2) Grant trust and verify full profile: read -> write -> edit (with persisted EditDiffRef) and non-workspace write block.
	trusted.Store(true)
	fullSess, err := st.CreateSession(ctx, store.Session{Title: "tools-integration-full"})
	if err != nil {
		t.Fatalf("CreateSession(full): %v", err)
	}
	fullRun, err := st.CreateRun(ctx, store.Run{
		SessionID:   fullSess.ID,
		ToolProfile: string(core.ToolProfileFull),
		Status:      store.RunStatusRunning,
	})
	if err != nil {
		t.Fatalf("CreateRun(full): %v", err)
	}

	// Step 1: two concurrent read calls (verify both read_only and persisted SideEffect=false).
	readBlocks := executeTestStep(ctx, t, st, exec, fullRun, 1, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_r1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"README.md"}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_r2", ToolName: "read", ToolInput: json.RawMessage(`{"path":"src/main.go"}`)},
	})
	if readBlocks[0].IsError || readBlocks[1].IsError {
		t.Fatalf("trusted reads failed: %+v", readBlocks)
	}
	step1Acts := listStepActions(ctx, t, st, fullRun.ID, 1)
	for _, a := range step1Acts {
		if a.SideEffect {
			t.Errorf("read action %s persisted SideEffect=true, want false", a.ID)
		}
		if !strings.HasPrefix(a.ResolvedTarget, tools.TargetPrefixWorkspace) {
			t.Errorf("read action %s ResolvedTarget=%q, want workspace: prefix", a.ID, a.ResolvedTarget)
		}
	}

	// Step 2: write new file, edit existing file with version, and attempt non-workspace write (blocked in ClassifyCall).
	vMain := memFS.versionOf("src/main.go")
	editInput, _ := json.Marshal(map[string]any{
		"path":             "src/main.go",
		"old_text":         `const msg = "old"`,
		"new_text":         `const msg = "new"`,
		"expected_version": vMain,
	})
	mutBlocks := executeTestStep(ctx, t, st, exec, fullRun, 2, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_w_new", ToolName: "write", ToolInput: json.RawMessage(`{"path":"notes.txt","content":"created","create_only":true}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_e_main", ToolName: "edit", ToolInput: editInput},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_w_web", ToolName: "write", ToolInput: json.RawMessage(`{"path":"https://example.com/a","content":"nope"}`)},
	})
	if mutBlocks[0].IsError || !strings.Contains(mutBlocks[0].ToolOutput, "status: created") {
		t.Fatalf("write new failed: %+v", mutBlocks[0])
	}
	if mutBlocks[1].IsError || !strings.Contains(mutBlocks[1].ToolOutput, "status: edited") {
		t.Fatalf("edit main failed: %+v", mutBlocks[1])
	}
	if !mutBlocks[2].IsError || !strings.Contains(mutBlocks[2].ToolOutput, "metadata classification failed") {
		t.Fatalf("non-workspace write should be blocked at classification: %+v", mutBlocks[2])
	}

	step2Acts := listStepActions(ctx, t, st, fullRun.ID, 2)
	if len(step2Acts) != 3 {
		t.Fatalf("step 2 actions len = %d, want 3", len(step2Acts))
	}
	if step2Acts[1].State != store.ActionStateAccepted || step2Acts[1].EditDiffRef == "" {
		t.Fatalf("edit action should persist ACCEPTED and EditDiffRef, got %+v", step2Acts[1])
	}
	if step2Acts[2].State != store.ActionStateBlocked {
		t.Fatalf("non-workspace write action should be BLOCKED, got %+v", step2Acts[2])
	}

	trusted.Store(false)
	vMem := memKnowledge.versionOf("global/MEMORY.md")
	memEditInput, _ := json.Marshal(map[string]any{
		"path":             "memory://global/MEMORY.md",
		"old_text":         "pref=old",
		"new_text":         "pref=new",
		"expected_version": vMem,
	})
	memBlocks := executeTestStep(ctx, t, st, exec, fullRun, 3, []model.ContentBlock{
		{Type: model.BlockTypeToolUse, ToolUseID: "u_m_write", ToolName: "write", ToolInput: json.RawMessage(`{"path":"memory://global/notes.md","content":"# Notes\n","create_only":true}`)},
		{Type: model.BlockTypeToolUse, ToolUseID: "u_m_edit", ToolName: "edit", ToolInput: memEditInput},
	})
	if memBlocks[0].IsError || !strings.Contains(memBlocks[0].ToolOutput, "status: created") {
		t.Fatalf("memory write under full failed: %+v", memBlocks[0])
	}
	if memBlocks[1].IsError || !strings.Contains(memBlocks[1].ToolOutput, "status: edited") {
		t.Fatalf("memory edit under full failed: %+v", memBlocks[1])
	}
	if gotSess := memKnowledge.lastSession(); gotSess != fullSess.ID {
		t.Fatalf("memory mutate SessionID = %q, want %q", gotSess, fullSess.ID)
	}
	step3Acts := listStepActions(ctx, t, st, fullRun.ID, 3)
	if len(step3Acts) != 2 || step3Acts[0].ResolvedTarget != "memory:global/notes.md" || step3Acts[0].State != store.ActionStateAccepted || step3Acts[0].EditDiffRef == "" {
		t.Fatalf("unexpected memory write action: %+v", step3Acts)
	}
	if step3Acts[1].ResolvedTarget != "memory:global/MEMORY.md" || step3Acts[1].State != store.ActionStateAccepted || step3Acts[1].EditDiffRef == "" {
		t.Fatalf("unexpected memory edit action: %+v", step3Acts)
	}
}

// TestInvariant_ConcurrentOptimisticEditConflict guards Issue #5 §3.2 invariant 8 under real concurrency:
// when two goroutines race to edit the same file with the same expected_version, exactly one succeeds
// and the other receives a recoverable version_conflict error without clobbering the winner.
func TestInvariant_ConcurrentOptimisticEditConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memFS := newInMemoryWorkspace(map[string]string{
		"counter.txt": "value=0\n",
	})
	et := tools.NewEditTool(memFS)
	initialVersion := memFS.versionOf("counter.txt")

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]core.Result, 2)
	errs := make([]error, 2)

	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			in, _ := json.Marshal(map[string]any{
				"path":             "counter.txt",
				"old_text":         "value=0",
				"new_text":         fmt.Sprintf("value=%d", idx+1),
				"expected_version": initialVersion,
			})
			results[idx], errs[idx] = et.Execute(ctx, core.Call{ToolName: tools.ToolNameEdit, Input: in})
		}(i)
	}
	close(start)
	wg.Wait()

	successes, conflicts, winnerIdx := 0, 0, -1
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("goroutine %d returned fatal error: %v", i, errs[i])
		}
		switch {
		case !results[i].IsError:
			successes++
			winnerIdx = i
		case results[i].Metadata["error_code"] == "version_conflict":
			conflicts++
		default:
			t.Fatalf("goroutine %d returned unexpected error: %+v", i, results[i])
		}
	}
	if successes != 1 || conflicts != 1 || winnerIdx < 0 {
		t.Fatalf("expected exactly 1 success and 1 version_conflict, got successes=%d conflicts=%d", successes, conflicts)
	}

	finalRead, err := memFS.ReadFile(ctx, tools.ReadFileRequest{Path: "counter.txt"})
	if err != nil {
		t.Fatalf("ReadFile(counter.txt) after concurrent edit: %v", err)
	}
	wantContent := fmt.Sprintf("value=%d\n", winnerIdx+1)
	if finalRead.Content != wantContent {
		t.Fatalf("counter.txt content = %q, want winner[%d] content %q", finalRead.Content, winnerIdx, wantContent)
	}
}

func executeTestStep(
	ctx context.Context,
	t *testing.T,
	st *store.Store,
	exec *core.ActionExecutor,
	run store.Run,
	stepNo int,
	toolUses []model.ContentBlock,
) []model.ContentBlock {
	t.Helper()
	prepared, err := exec.PrepareStepActions(ctx, run, stepNo, toolUses)
	if err != nil {
		t.Fatalf("PrepareStepActions(step=%d): %v", stepNo, err)
	}
	_, committed, err := st.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        stepNo,
		Message: store.StoredMessage{
			Role:       model.RoleAssistant,
			Content:    toolUses,
			StopReason: model.StopReasonToolUse,
		},
		Actions: prepared,
	})
	if err != nil {
		t.Fatalf("CommitAssistantStepActions(step=%d): %v", stepNo, err)
	}
	blocks, err := exec.ExecuteStepActions(ctx, run, committed)
	if err != nil {
		t.Fatalf("ExecuteStepActions(step=%d): %v", stepNo, err)
	}
	return blocks
}

func listStepActions(ctx context.Context, t *testing.T, st *store.Store, runID string, stepNo int) []store.Action {
	t.Helper()
	all, err := st.ListActionsByRun(ctx, runID)
	if err != nil {
		t.Fatalf("ListActionsByRun: %v", err)
	}
	var out []store.Action
	for _, a := range all {
		if a.StepNo == stepNo {
			out = append(out, a)
		}
	}
	return out
}

func defNames(defs []core.Definition) []string {
	out := make([]string, len(defs))
	for i := range defs {
		out[i] = defs[i].Name
	}
	return out
}

type inMemoryWorkspace struct {
	mu            sync.Mutex
	files         map[string]string
	seq           int
	lastSessionID string
	writes        atomic.Int32
	edits         atomic.Int32
}

func newInMemoryWorkspace(seed map[string]string) *inMemoryWorkspace {
	cp := make(map[string]string, len(seed))
	for k, v := range seed {
		cp[k] = v
	}
	return &inMemoryWorkspace{files: cp}
}

func versionHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func (w *inMemoryWorkspace) versionOf(p string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return versionHash(w.files[p])
}

func (w *inMemoryWorkspace) lastSession() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastSessionID
}

func (w *inMemoryWorkspace) ReadFile(_ context.Context, req tools.ReadFileRequest) (tools.ReadFileResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastSessionID = req.SessionID
	content, ok := w.files[req.Path]
	if !ok {
		return tools.ReadFileResult{}, tools.ErrNotFound
	}
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}
	return tools.ReadFileResult{
		Path:       req.Path,
		Content:    content,
		Version:    versionHash(content),
		StartLine:  1,
		EndLine:    len(lines),
		TotalLines: len(lines),
		TotalBytes: int64(len(content)),
	}, nil
}

func (w *inMemoryWorkspace) WriteFile(_ context.Context, req tools.WriteFileRequest) (tools.WriteFileResult, error) {
	w.writes.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastSessionID = req.SessionID

	cur, exists := w.files[req.Path]
	if req.CreateOnly && exists {
		return tools.WriteFileResult{}, tools.ErrAlreadyExists
	}
	if req.ExpectedVersion != "" && (!exists || versionHash(cur) != req.ExpectedVersion) {
		return tools.WriteFileResult{}, &tools.VersionConflictError{
			Path:            req.Path,
			ExpectedVersion: req.ExpectedVersion,
			CurrentVersion:  versionHash(cur),
		}
	}
	w.files[req.Path] = req.Content
	w.seq++
	return tools.WriteFileResult{
		Path:         req.Path,
		Version:      versionHash(req.Content),
		Created:      !exists,
		BytesWritten: len(req.Content),
		EditDiffRef:  fmt.Sprintf("diff:w:%d", w.seq),
	}, nil
}

func (w *inMemoryWorkspace) EditFile(_ context.Context, req tools.EditFileRequest) (tools.EditFileResult, error) {
	w.edits.Add(1)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastSessionID = req.SessionID

	cur, exists := w.files[req.Path]
	if !exists {
		return tools.EditFileResult{}, tools.ErrNotFound
	}
	curVer := versionHash(cur)
	if req.ExpectedVersion != "" && curVer != req.ExpectedVersion {
		return tools.EditFileResult{}, &tools.VersionConflictError{
			Path:            req.Path,
			ExpectedVersion: req.ExpectedVersion,
			CurrentVersion:  curVer,
		}
	}
	count := strings.Count(cur, req.OldText)
	if count == 0 {
		return tools.EditFileResult{}, tools.ErrEditMatchNotFound
	}
	if count > 1 && !req.ReplaceAll {
		return tools.EditFileResult{}, &tools.AmbiguousMatchError{Path: req.Path, MatchCount: count}
	}
	updated := strings.ReplaceAll(cur, req.OldText, req.NewText)
	w.files[req.Path] = updated
	w.seq++
	return tools.EditFileResult{
		Path:         req.Path,
		Version:      versionHash(updated),
		Replacements: count,
		EditDiffRef:  fmt.Sprintf("diff:e:%d:%s", w.seq, req.Path),
		DiffSummary:  fmt.Sprintf("%d replacement(s)", count),
	}, nil
}

func (w *inMemoryWorkspace) ReadKnowledge(ctx context.Context, req tools.ReadKnowledgeRequest) (tools.ReadKnowledgeResult, error) {
	res, err := w.ReadFile(ctx, tools.ReadFileRequest(req))
	if err != nil {
		return tools.ReadKnowledgeResult{}, err
	}
	return tools.ReadKnowledgeResult{
		Path:             res.Path,
		Content:          res.Content,
		Version:          res.Version,
		StartLine:        res.StartLine,
		EndLine:          res.EndLine,
		TotalLines:       res.TotalLines,
		TotalBytes:       res.TotalBytes,
		Truncated:        res.Truncated,
		NextOffset:       res.NextOffset,
		WrappedLongLines: res.WrappedLongLines,
	}, nil
}

func (w *inMemoryWorkspace) WriteKnowledge(ctx context.Context, req tools.WriteKnowledgeRequest) (tools.WriteKnowledgeResult, error) {
	res, err := w.WriteFile(ctx, tools.WriteFileRequest(req))
	return tools.WriteKnowledgeResult(res), err
}

func (w *inMemoryWorkspace) EditKnowledge(ctx context.Context, req tools.EditKnowledgeRequest) (tools.EditKnowledgeResult, error) {
	res, err := w.EditFile(ctx, tools.EditFileRequest(req))
	return tools.EditKnowledgeResult(res), err
}
