package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/tools"
)

func execHostTool(t *testing.T, host *HostRuntime, sessID, name string, args map[string]any) core.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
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
	const authSecret = "eri-live-auth-secret-token-9876543210"
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	authStore, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
	if err != nil || authStore.SetCredential("mock", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: authSecret}) != nil {
		t.Fatalf("seed auth.json failed: %v", err)
	}
	orphan := filepath.Join(home, "builtin", "skills", "stale-orphan", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil || os.WriteFile(orphan, []byte("orphan"), 0o600) != nil {
		t.Fatalf("seed orphan failed: %v", err)
	}
	host, err := NewHostRuntime(home)
	if err != nil {
		t.Fatalf("NewHostRuntime: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("stale builtin orphan still exists: err=%v", err)
	}

	proj, _ := host.Store.CreateProject(ctx, store.Project{Name: "KnowProj"})
	sessProj, _ := host.Store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "with-proj"})
	sessNoProj, _ := host.Store.CreateSession(ctx, store.Session{Title: "no-proj"})

	t.Run("workspace_resolver_never_exposes_scratch_or_missing_dir", func(t *testing.T) {
		res := newWorkspaceKnowledgeResolver(host.Workspace)
		if ws, err := res(ctx, sessNoProj.ID, ""); err != nil || ws.Bound || ws.Dir != "" {
			t.Fatalf("unbound scratch session got=%+v err=%v", ws, err)
		}
		boundDir := t.TempDir()
		if _, err := host.Workspace.BindSessionDir(ctx, sessNoProj.ID, boundDir); err != nil {
			t.Fatal(err)
		}
		if ws, err := res(ctx, sessNoProj.ID, ""); err != nil || !ws.Bound || !ws.DirReady || ws.Dir == "" {
			t.Fatalf("bound session got=%+v err=%v", ws, err)
		}
		_ = os.RemoveAll(boundDir)
		if ws, err := res(ctx, sessNoProj.ID, ""); err != nil || !ws.Bound || ws.DirReady || ws.Dir != "" {
			t.Fatalf("missing bound dir got=%+v err=%v", ws, err)
		}
	})

	t.Run("memory_tools_read_write_edit_conflict_secret_and_isolation", func(t *testing.T) {
		w1 := execHostTool(t, host, sessProj.ID, tools.ToolNameWrite, map[string]any{"path": "memory://project/notes.md", "content": "line1\nline2\nline3\n"})
		if w1.IsError || w1.Metadata["created"] != "true" || w1.Metadata["version"] == "" {
			t.Fatalf("write create failed: %+v", w1)
		}
		v1 := w1.Metadata["version"]
		rPage := execHostTool(t, host, sessProj.ID, tools.ToolNameRead, map[string]any{"path": "memory://project/notes.md", "offset": 2, "limit": 1})
		if rPage.IsError || !strings.Contains(rPage.Output, "line2") || rPage.Metadata["next_offset"] != "3" || rPage.Metadata["version"] != v1 {
			t.Fatalf("paginated read failed: %+v", rPage)
		}
		e1 := execHostTool(t, host, sessProj.ID, tools.ToolNameEdit, map[string]any{"path": "memory://project/notes.md", "old_text": "line2", "new_text": "line2-edited", "expected_version": v1})
		if e1.IsError || e1.Metadata["version"] == "" || e1.Metadata["version"] == v1 {
			t.Fatalf("edit failed: %+v", e1)
		}
		v2 := e1.Metadata["version"]

		for _, tc := range []struct {
			name, tool, sessID, wantCode, forbid string
			args                                 map[string]any
		}{
			{"create_only_exists", tools.ToolNameWrite, sessProj.ID, "already_exists", "", map[string]any{"path": "memory://project/notes.md", "content": "x", "create_only": true}},
			{"stale_write_conflict", tools.ToolNameWrite, sessProj.ID, "version_conflict", "", map[string]any{"path": "memory://project/notes.md", "content": "x", "expected_version": v1}},
			{"stale_edit_conflict", tools.ToolNameEdit, sessProj.ID, "version_conflict", "", map[string]any{"path": "memory://project/notes.md", "old_text": "line1", "new_text": "z", "expected_version": v1}},
			{"edit_not_found", tools.ToolNameEdit, sessProj.ID, "match_not_found", "", map[string]any{"path": "memory://project/notes.md", "old_text": "missing", "new_text": "z"}},
			{"secret_regex", tools.ToolNameWrite, sessProj.ID, "secret_detected", "ghp_1234567890", map[string]any{"path": "memory://global/sec.md", "content": "tok=ghp_1234567890abcdef1234567890abcdef1234"}},
			{"secret_live_auth", tools.ToolNameEdit, sessProj.ID, "secret_detected", authSecret, map[string]any{"path": "memory://project/notes.md", "old_text": "line1", "new_text": "k=" + authSecret, "expected_version": v2}},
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
		entries, err := os.ReadDir(filepath.Join(home, "memory", "projects", proj.ID))
		if err != nil || len(entries) != 1 || entries[0].Name() != "notes.md" {
			t.Fatalf("tool conflicts must not create .conflict draft files: entries=%v err=%v", entries, err)
		}
	})
}

func TestCompactionInvalidatorRefreshesKnowledgeLayer1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	host, err := NewHostRuntime(filepath.Join(t.TempDir(), "eri-home"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	sess, _ := host.Store.CreateSession(ctx, store.Session{Title: "compact-l1"})
	w1, err := host.Knowledge.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "MEM_V1_CANARY\n"})
	if err != nil {
		t.Fatal(err)
	}
	in := core.ContextHookInput{Session: sess}
	if c1, err := host.Knowledge.BuildContext(ctx, in); err != nil || !strings.Contains(strings.Join(c1.Layer1Segments, "\n"), "MEM_V1_CANARY") {
		t.Fatalf("initial Layer 1 missing V1: %+v err=%v", c1, err)
	}
	if _, err := host.Knowledge.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "MEM_V2_CANARY\n", ExpectedVersion: w1.Version}); err != nil {
		t.Fatal(err)
	}
	inv := newCompactionInvalidator(host.Context, host.Knowledge)
	_, _ = inv.beforeHook().BuildContext(ctx, in)
	msg, _ := host.Store.AppendMessage(ctx, store.StoredMessage{SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "hi"}}})
	if _, err := host.Context.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: sess.ID, UpToSeq: msg.Seq, SummaryText: "## Goal\nDone"}); err != nil {
		t.Fatal(err)
	}
	_, _ = inv.afterHook().BuildContext(ctx, in)
	if c2, err := host.Knowledge.BuildContext(ctx, in); err != nil || !strings.Contains(strings.Join(c2.Layer1Segments, "\n"), "MEM_V2_CANARY") {
		t.Fatalf("Layer 1 was not refreshed after Tier 2 compaction: %+v err=%v", c2, err)
	}
}
