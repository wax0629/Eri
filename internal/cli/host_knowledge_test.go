package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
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

func TestCompactionInvalidatorRefreshesKnowledgeLayer1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	host, err := NewHostRuntime(filepath.Join(t.TempDir(), "eri-home"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	sess, _ := host.Store.CreateSession(ctx, store.Session{Title: "compact-l1"})
	w1, _ := host.Knowledge.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "MEM_V1_CANARY\n"})
	inv, in := newCompactionInvalidator(host.Context, host.Knowledge), core.ContextHookInput{Session: sess, Provider: model.NewReplayProvider(nil)}
	_, _ = inv.beforeHook().BuildContext(ctx, in)
	if c1, err := host.Knowledge.BuildContext(ctx, in); err != nil || !strings.Contains(strings.Join(c1.Layer1Segments, "\n"), "MEM_V1_CANARY") {
		t.Fatalf("initial Layer 1 missing V1: %+v err=%v", c1, err)
	}
	for i, tc := range []struct{ content, want string }{{"MEM_V2_CANARY\n", "MEM_V2_CANARY"}, {"MEM_V3_CANARY\n", "MEM_V3_CANARY"}} {
		w1, _ = host.Knowledge.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: tc.content, ExpectedVersion: w1.Version})
		msg, _ := host.Store.AppendMessage(ctx, store.StoredMessage{SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: tc.want}}})
		_, _ = host.Context.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: sess.ID, UpToSeq: msg.Seq, SummaryText: "## Goal\n" + tc.want})
		in.StoredMessages = []store.StoredMessage{msg}
		if i == 0 {
			_, _ = inv.afterHook().BuildContext(ctx, in)
		} else {
			// Simulate ContextExhaustedError/cancel skipping afterHook: next turn's beforeHook must still refresh.
			_, _ = inv.beforeHook().BuildContext(ctx, in)
		}
		if c, err := host.Knowledge.BuildContext(ctx, in); err != nil || !strings.Contains(strings.Join(c.Layer1Segments, "\n"), tc.want) {
			t.Fatalf("Layer 1 not refreshed for %s: %+v err=%v", tc.want, c, err)
		}
	}
}
