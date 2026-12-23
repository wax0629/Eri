package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/tools"
)

func execHostTool(t *testing.T, host *HostRuntime, sessID, name string, args map[string]any) core.Result {
	t.Helper()
	raw, _ := json.Marshal(args)
	tool, ok := host.Runtime.Tools().Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	res, err := tool.Execute(context.Background(), core.Call{ToolUseID: "call_" + name, SessionID: sessID, ToolName: name, Input: raw})
	if err != nil {
		t.Fatalf("tool %s Execute error: %v", name, err)
	}
	return res
}

func TestHostKnowledgeAssemblyAndMemoryTools(t *testing.T) {
	t.Parallel()
	ctx, home := context.Background(), filepath.Join(t.TempDir(), "eri-home")
	const startupSecret, liveSecret = "eri-startup-auth-secret-9876543210", "eri-runtime-added-secret-1122334455"
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	authStore, _ := model.OpenAuthStore(filepath.Join(home, "auth.json"))
	_ = authStore.SetCredential("mock", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: startupSecret})
	orphan := filepath.Join(home, "builtin", "skills", "stale-orphan", "SKILL.md")
	_ = os.MkdirAll(filepath.Dir(orphan), 0o755)
	_ = os.WriteFile(orphan, []byte("orphan"), 0o600)
	host, err := NewHostRuntime(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("stale builtin orphan still exists: err=%v", err)
	}
	if err := host.Runtime.Auth().SetCredential("dynamic", model.AuthCredential{Type: model.AuthTypeBearer, Token: liveSecret}); err != nil {
		t.Fatal(err)
	}

	proj, _ := host.Store.CreateProject(ctx, store.Project{Name: "KnowProj"})
	sessProj, _ := host.Store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "with-proj"})
	sessNoProj, _ := host.Store.CreateSession(ctx, store.Session{Title: "no-proj"})

	res := newWorkspaceKnowledgeResolver(host.Workspace)
	if ws, err := res(ctx, sessNoProj.ID, ""); err != nil || ws.Bound || ws.Dir != "" {
		t.Fatalf("scratch session got=%+v err=%v", ws, err)
	}
	boundDir := t.TempDir()
	_, _ = host.Workspace.BindSessionDir(ctx, sessNoProj.ID, boundDir)
	if ws, err := res(ctx, sessNoProj.ID, ""); err != nil || !ws.Bound || !ws.DirReady || ws.Dir == "" {
		t.Fatalf("bound session got=%+v err=%v", ws, err)
	}
	_ = os.RemoveAll(boundDir)
	if ws, err := res(ctx, sessNoProj.ID, ""); err != nil || !ws.Bound || ws.DirReady || ws.Dir != "" {
		t.Fatalf("missing bound dir got=%+v err=%v", ws, err)
	}

	t.Run("memory_tools_matrix", func(t *testing.T) {
		w1 := execHostTool(t, host, sessProj.ID, tools.ToolNameWrite, map[string]any{"path": "memory://project/notes.md", "content": "line1\nline2\nline3\n"})
		v1 := w1.Metadata["version"]
		if w1.IsError || w1.Metadata["created"] != "true" || v1 == "" {
			t.Fatalf("write create failed: %+v", w1)
		}
		if rPage := execHostTool(t, host, sessProj.ID, tools.ToolNameRead, map[string]any{"path": "memory://project/notes.md", "offset": 2, "limit": 1}); rPage.IsError || !strings.Contains(rPage.Output, "line2") || rPage.Metadata["next_offset"] != "3" || rPage.Metadata["version"] != v1 {
			t.Fatalf("paginated read failed: %+v", rPage)
		}
		e1 := execHostTool(t, host, sessProj.ID, tools.ToolNameEdit, map[string]any{"path": "memory://project/notes.md", "old_text": "line2", "new_text": "line2-edited", "expected_version": v1})
		v2 := e1.Metadata["version"]
		if e1.IsError || v2 == "" || v2 == v1 {
			t.Fatalf("edit failed: %+v", e1)
		}
		if w := execHostTool(t, host, sessProj.ID, tools.ToolNameWrite, map[string]any{"path": "memory://global/long.md", "content": strings.Repeat("测", tools.DefaultBlobReadMaxBytes/2)}); w.IsError {
			t.Fatalf("write long line failed: %+v", w)
		}
		if r1 := execHostTool(t, host, sessProj.ID, tools.ToolNameRead, map[string]any{"path": "memory://global/long.md"}); r1.IsError || r1.Metadata["wrapped_long_lines"] != "true" || r1.Metadata["next_offset"] != "2" || len(r1.Output) > tools.DefaultBlobReadMaxBytes+512 || !utf8.ValidString(r1.Output) {
			t.Fatalf("wrapped read invalid: meta=%+v len=%d", r1.Metadata, len(r1.Output))
		}
		if r2 := execHostTool(t, host, sessProj.ID, tools.ToolNameRead, map[string]any{"path": "memory://global/long.md", "offset": 2}); r2.IsError || !utf8.ValidString(r2.Output) {
			t.Fatalf("wrapped read page 2 invalid: %+v", r2)
		}

		for _, tc := range []struct {
			name, tool, sessID, wantCode, forbid string
			args                                 map[string]any
		}{
			{"create_only_exists", tools.ToolNameWrite, sessProj.ID, "already_exists", "", map[string]any{"path": "memory://project/notes.md", "content": "x", "create_only": true}},
			{"stale_write_conflict", tools.ToolNameWrite, sessProj.ID, "version_conflict", "", map[string]any{"path": "memory://project/notes.md", "content": "x", "expected_version": v1}},
			{"stale_edit_conflict", tools.ToolNameEdit, sessProj.ID, "version_conflict", "", map[string]any{"path": "memory://project/notes.md", "old_text": "line1", "new_text": "z", "expected_version": v1}},
			{"edit_not_found", tools.ToolNameEdit, sessProj.ID, "match_not_found", "", map[string]any{"path": "memory://project/notes.md", "old_text": "missing", "new_text": "z"}},
			{"secret_regex", tools.ToolNameWrite, sessProj.ID, "secret_detected", "ghp_1234567890", map[string]any{"path": "memory://global/sec.md", "content": "tok=ghp_1234567890abcdef1234567890abcdef1234"}},
			{"secret_startup_auth", tools.ToolNameEdit, sessProj.ID, "secret_detected", startupSecret, map[string]any{"path": "memory://project/notes.md", "old_text": "line1", "new_text": "k=" + startupSecret, "expected_version": v2}},
			{"secret_runtime_auth", tools.ToolNameWrite, sessProj.ID, "secret_detected", liveSecret, map[string]any{"path": "memory://global/dyn.md", "content": "k=" + liveSecret}},
			{"projectless_memory", tools.ToolNameRead, sessNoProj.ID, "invalid_arguments", "", map[string]any{"path": "memory://project/notes.md"}},
			{"invalid_ext", tools.ToolNameRead, sessProj.ID, "invalid_arguments", "", map[string]any{"path": "memory://global/bad.txt"}},
			{"missing_file", tools.ToolNameRead, sessProj.ID, "not_found", "", map[string]any{"path": "memory://global/missing.md"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := execHostTool(t, host, tc.sessID, tc.tool, tc.args)
				if !got.IsError || got.Metadata["error_code"] != tc.wantCode {
					t.Fatalf("got isError=%v code=%q output=%q, want %q", got.IsError, got.Metadata["error_code"], got.Output, tc.wantCode)
				}
				if tc.forbid != "" && strings.Contains(got.Output, tc.forbid) {
					t.Fatalf("tool output leaked forbidden secret %q", tc.forbid)
				}
			})
		}
		if entries, err := os.ReadDir(filepath.Join(home, "memory", "projects", proj.ID)); err != nil || len(entries) != 1 || entries[0].Name() != "notes.md" {
			t.Fatalf("tool conflicts must not create .conflict draft files: entries=%v err=%v", entries, err)
		}
	})
}

type compactCaptureProvider struct {
	mu          sync.Mutex
	mainSystems []string
	compCalls   int
	onCompact   func()
}

func (p *compactCaptureProvider) Name() string { return "mock" }

func (p *compactCaptureProvider) Stream(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	ch := make(chan model.StreamEvent, 2)
	p.mu.Lock()
	if req.Metadata[model.MetadataKeyPurpose] == string(model.UsagePurposeCompaction) {
		p.compCalls++
		cb := p.onCompact
		p.mu.Unlock()
		if cb != nil {
			cb()
		}
		ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "## Goal\nAuto compacted summary.\n"}
		ch <- model.StreamEvent{Type: model.StreamEventDone, Usage: &model.Usage{UncachedInputTokens: 200, OutputTokens: 30}, StopReason: model.StopReasonStop}
		close(ch)
		return ch, nil
	}
	p.mainSystems = append(p.mainSystems, req.System)
	p.mu.Unlock()
	ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "ok"}
	ch <- model.StreamEvent{Type: model.StreamEventDone, Usage: &model.Usage{UncachedInputTokens: 300, OutputTokens: 10}, StopReason: model.StopReasonStop}
	close(ch)
	return ch, nil
}

func waitRunTerminal(t *testing.T, st *store.Store, sessID string, wantCompleted int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runs, _ := st.ListRuns(context.Background(), sessID)
		done := 0
		for _, r := range runs {
			if r.Status.IsTerminal() {
				if r.Status != store.RunStatusCompleted {
					t.Fatalf("run %s ended with status=%s err=%s", r.ID, r.Status, r.ErrorMessage)
				}
				done++
			}
		}
		if done >= wantCompleted {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d completed runs on %s", wantCompleted, sessID)
}

func TestAutoTier2CompactionRefreshesFirstMainRequestAndSymlinkHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realHome := filepath.Join(t.TempDir(), "real-eri-home")
	if err := os.MkdirAll(realHome, 0o700); err != nil {
		t.Fatal(err)
	}
	linkHome := filepath.Join(t.TempDir(), "link-eri-home")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	prov := &compactCaptureProvider{}
	spec := model.ModelSpec{Provider: "mock", Model: "m32k", WireAPI: model.WireAPIOpenAICompletions, ContextWindow: 32000, MaxOutput: 4096}
	host, err := NewHostRuntime(linkHome,
		core.WithProvider("mock", prov), core.WithModelSpec("mock/m32k", spec),
		core.WithDefaultModel("mock/m32k"), core.WithPollInterval(5*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntime(symlink home) failed: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err := host.Runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}

	wsDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("BOUND_AGENTS_TO_UNBIND\n"), 0o600)
	sess, _ := host.Store.CreateSession(ctx, store.Session{Title: "auto-compact-l1", ActiveModel: "mock/m32k"})
	_, _ = host.Workspace.BindSessionDir(ctx, sess.ID, wsDir)
	w1, _ := host.Knowledge.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "MEM_V1_CANARY\n"})

	// Turn 1 locks V1 + BOUND_AGENTS_TO_UNBIND.
	if _, _, err := host.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{SessionID: sess.ID, IdempotencyKey: "k1", Text: "turn 1"}); err != nil {
		t.Fatal(err)
	}
	waitRunTerminal(t, host.Store, sess.ID, 1)

	// Update memory to V2 on disk, seed enough history to exceed 32K T2 threshold, and unbind workspace mid-compaction.
	_, _ = host.Knowledge.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "MEM_V2_CANARY\n", ExpectedVersion: w1.Version})
	pad := strings.Repeat("history padding block 0123456789abcdef ", 260)
	for range 12 {
		_, _ = host.Store.AppendMessage(ctx, store.StoredMessage{SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: pad}}})
		_, _ = host.Store.AppendMessage(ctx, store.StoredMessage{SessionID: sess.ID, Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: pad}}})
	}
	prov.mu.Lock()
	prov.onCompact = func() { _ = host.Workspace.UnbindSessionDir(context.Background(), sess.ID) }
	prov.mu.Unlock()

	if _, _, err := host.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{SessionID: sess.ID, IdempotencyKey: "k2", Text: "turn 2 triggers auto compact"}); err != nil {
		t.Fatal(err)
	}
	waitRunTerminal(t, host.Store, sess.ID, 2)

	prov.mu.Lock()
	defer prov.mu.Unlock()
	comps, err := host.Context.ListCompactions(ctx, sess.ID)
	if err != nil || len(comps) != 1 || prov.compCalls < 1 || len(prov.mainSystems) != 2 {
		t.Fatalf("comps=%d err=%v compCalls=%d mainSystems=%d, want 1 compaction and 2 main calls", len(comps), err, prov.compCalls, len(prov.mainSystems))
	}
	if !strings.Contains(prov.mainSystems[0], "MEM_V1_CANARY") || !strings.Contains(prov.mainSystems[0], "BOUND_AGENTS_TO_UNBIND") {
		t.Fatalf("turn 1 missing initial Layer 1: %q", prov.mainSystems[0])
	}
	// Very first main request after auto Tier 2 compaction must already carry V2 and omit unbound AGENTS.md.
	if !strings.Contains(prov.mainSystems[1], "MEM_V2_CANARY") || strings.Contains(prov.mainSystems[1], "MEM_V1_CANARY") || strings.Contains(prov.mainSystems[1], "BOUND_AGENTS_TO_UNBIND") {
		t.Fatalf("first main request after auto compaction used stale Layer 1: %q", prov.mainSystems[1])
	}
}
