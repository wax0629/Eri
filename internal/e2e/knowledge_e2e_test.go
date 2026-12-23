//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/knowledge"
)

type (
	knowMemDTO struct {
		Path, Content, Version string
		Created                bool
		IsIndex                bool `json:"is_index"`
	}
	knowSkillItemDTO struct {
		Name, Description, Source, Path string
		Archived                        bool
	}
	knowSkillsDTO struct {
		Items    []knowSkillItemDTO `json:"items"`
		AgentsMD struct {
			Path              string
			Loaded, Truncated bool
			Lines             int
			TotalLines        int `json:"total_lines"`
		} `json:"agents_md"`
	}
	knowErrEnvelope struct {
		Error struct {
			Code    string
			Details map[string]any
		}
	}
	knowEnvCfg struct {
		preSetup func(home string)
		hostOpts cli.HostOptions
		replyPad string
	}
	knowE2EEnv struct {
		home, baseURL, lastSys string
		host                   *cli.HostRuntime
		api                    *e2eAPIClient
		mu                     sync.Mutex
		nextTools              []ctxToolCall
	}
)

func newKnowEnv(t *testing.T, cfg knowEnvCfg) *knowE2EEnv {
	t.Helper()
	home := filepath.Join(realTempDir(t), "eri-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if cfg.preSetup != nil {
		cfg.preSetup(home)
	}
	env := &knowE2EEnv{home: home}
	prov := &dynamicE2EProvider{
		name: "replay-know",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			if req.Metadata[model.MetadataKeyPurpose] == string(model.UsagePurposeCompaction) {
				return emitTextTurn("## 1. Current Goal & Active User Statements\nCompacted summary.", model.StopReasonStop, ctxUsage(400, 40))
			}
			env.mu.Lock()
			env.lastSys = req.System
			calls := env.nextTools
			env.nextTools = nil
			env.mu.Unlock()
			if len(calls) > 0 {
				return emitToolTurn(nil, calls...)
			}
			return emitTextTurn("ok "+cfg.replyPad, model.StopReasonStop, nil)
		},
	}
	host, err := cli.NewHostRuntimeWithOptions(home, cfg.hostOpts,
		core.WithDefaultModel("replay/k1"), core.WithWorkerCount(1), core.WithPollInterval(10*time.Millisecond), core.WithProvider("replay", prov),
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})
	if err := host.Runtime.Models().UpsertProvider("replay", model.ProviderConfig{
		Name: "Replay", WireAPI: model.WireAPIOpenAICompletions, BaseURL: "https://replay.local/v1", Models: []model.ModelConfig{ctxModelCfg("k1", 64000, 4096)},
	}); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	srv, err := server.New(host.Runtime, server.WithWorkspace(host.Workspace), server.WithProcesses(host.Processes), server.WithGit(host.Git), server.WithContext(host.Context), server.WithKnowledge(host.Knowledge), server.WithTelemetry(host.Telemetry))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		srv.Close()
		t.Fatalf("Runtime.Start: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Close(); ts.Close() })
	env.host, env.baseURL, env.api = host, ts.URL, newE2EAPIClient(ts.URL)
	return env
}

func (e *knowE2EEnv) queueTools(calls ...ctxToolCall) {
	e.mu.Lock()
	e.nextTools = calls
	e.mu.Unlock()
}

func (e *knowE2EEnv) createID(t *testing.T, path string, body map[string]any) string {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodPost, path, body, http.StatusCreated)
	return mustDecodeJSON[struct{ ID string }](t, raw).ID
}

func (e *knowE2EEnv) bindWS(t *testing.T, kind, id, dir string) {
	t.Helper()
	e.api.doJSON(t, http.MethodPut, "/api/"+kind+"/"+id+"/workspace", map[string]any{"root_path": dir}, http.StatusOK)
}

func (e *knowE2EEnv) sendOK(t *testing.T, sessionID, key, text string) (e2eRunDTO, string) {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodPost, "/api/sessions/"+sessionID+"/messages", map[string]any{"idempotency_key": key, "text": text}, http.StatusAccepted)
	runID, _ := waitE2ERunTerminalWithTimeout(t, e.api, sessionID, mustDecodeJSON[e2eSendMessageDTO](t, raw).EventID, 20*time.Second)
	rawRun, _ := e.api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
	run := mustDecodeJSON[e2eRunDTO](t, rawRun)
	if run.Status != store.RunStatusCompleted {
		t.Fatalf("run %s status=%s err=%q", key, run.Status, run.ErrorMessage)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return run, e.lastSys
}

func (e *knowE2EEnv) runActions(t *testing.T, runID string) wsE2ERunActionsDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodGet, "/api/runs/"+runID+"/actions", nil, http.StatusOK)
	return mustDecodeJSON[wsE2ERunActionsDTO](t, raw)
}

func (e *knowE2EEnv) getSkills(t *testing.T, q string) knowSkillsDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodGet, "/api/skills?"+q, nil, http.StatusOK)
	return mustDecodeJSON[knowSkillsDTO](t, raw)
}

func (e *knowE2EEnv) putMemoryOK(t *testing.T, body map[string]any) knowMemDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodPut, "/api/memory/file", body, http.StatusOK)
	return mustDecodeJSON[knowMemDTO](t, raw)
}

func (e *knowE2EEnv) listMemory(t *testing.T, q string) []knowMemDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodGet, "/api/memory?"+q, nil, http.StatusOK)
	return mustDecodeJSON[struct{ Items []knowMemDTO }](t, raw).Items
}

func (e *knowE2EEnv) doErr(t *testing.T, method, path string, body any, wantStatus int, wantCode string) (knowErrEnvelope, string) {
	t.Helper()
	raw, _ := e.api.doJSON(t, method, path, body, wantStatus)
	env := mustDecodeJSON[knowErrEnvelope](t, raw)
	if env.Error.Code != wantCode {
		t.Fatalf("%s %s error.code=%q, want %q; body=%s", method, path, env.Error.Code, wantCode, string(raw))
	}
	return env, string(raw)
}

func realTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(d); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(d)
}

func writeKnowFile(t *testing.T, fullPath, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(fullPath), err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", fullPath, err)
	}
	return fullPath
}

func writeKnowSkill(t *testing.T, skillsRoot, name, desc string, archived bool) string {
	t.Helper()
	arch := ""
	if archived {
		arch = "archived: true\n"
	}
	return writeKnowFile(t, filepath.Join(skillsRoot, name, "SKILL.md"), fmt.Sprintf("---\nname: %s\ndescription: %s\n%s---\n# %s\nSkill body for %s.\n", name, desc, arch, name, name))
}

func numberedLines(head, prefix string, n int) string {
	var b strings.Builder
	b.WriteString(head + "\n")
	for i := 2; i <= n; i++ {
		fmt.Fprintf(&b, "%s-%03d\n", prefix, i)
	}
	return b.String()
}

func assertSubstrs(t *testing.T, label, text string, want, forbid []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(text, s) {
			t.Errorf("%s missing %q", label, s)
		}
	}
	for _, s := range forbid {
		if strings.Contains(text, s) {
			t.Errorf("%s unexpectedly contains %q", label, s)
		}
	}
}

func TestKnowledgeWorkspaceAgentsMDAndUnbind(t *testing.T) {
	t.Parallel()

	var orphanPath string
	env := newKnowEnv(t, knowEnvCfg{preSetup: func(home string) {
		orphanPath = writeKnowFile(t, filepath.Join(home, "builtin", "skills", "stale-orphan", "SKILL.md"), "orphan")
	}})

	t.Run("capabilities_builtin_sync_and_unmounted_404", func(t *testing.T) {
		rawCaps, _ := env.api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
		if mods := mustDecodeJSON[server.Capabilities](t, rawCaps).Modules; !slices.Contains(mods, knowledge.CapabilityModule) {
			t.Fatalf("GET /api/capabilities modules=%v missing %q", mods, knowledge.CapabilityModule)
		}
		for _, p := range []string{orphanPath, filepath.Join(env.home, "builtin", "skills", ".gitkeep")} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("expected %s absent after startup sync, err=%v", p, err)
			}
		}
		bareRT, err := core.New(core.WithHome(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		bareSrv, err := server.New(bareRT)
		if err != nil {
			_ = bareRT.Close()
			t.Fatal(err)
		}
		bareTS := httptest.NewServer(bareSrv.Handler())
		t.Cleanup(func() { bareSrv.Close(); bareTS.Close(); _ = bareRT.Close() })
		for _, ep := range []string{"/api/memory?scope=global", "/api/skills"} {
			raw, _ := newE2EAPIClient(bareTS.URL).doJSON(t, http.MethodGet, ep, nil, http.StatusNotFound)
			if code := mustDecodeJSON[knowErrEnvelope](t, raw).Error.Code; code != server.ErrCodeNotFound {
				t.Fatalf("unmounted %s code=%q, want not_found", ep, code)
			}
		}
	})

	t.Run("scratch_not_scanned_and_fallback_files_ignored", func(t *testing.T) {
		scratchSess := env.createID(t, "/api/sessions", map[string]any{"title": "ScratchOnly"})
		rawWS, _ := env.api.doJSON(t, http.MethodGet, "/api/sessions/"+scratchSess+"/workspace", nil, http.StatusOK)
		ws := mustDecodeJSON[struct {
			Bound    bool   `json:"bound"`
			Source   string `json:"source"`
			RootPath string `json:"root_path"`
		}](t, rawWS)
		if ws.Bound || ws.Source != "scratch" || ws.RootPath == "" {
			t.Fatalf("unexpected scratch workspace: %+v", ws)
		}
		writeKnowFile(t, filepath.Join(ws.RootPath, "AGENTS.md"), "SCRATCH_AGENTS_FORBIDDEN\n")
		writeKnowSkill(t, filepath.Join(ws.RootPath, ".agents", "skills"), "scratch-sk", "SCRATCH_SKILL_FORBIDDEN", false)
		if sk := env.getSkills(t, "session_id="+scratchSess); sk.AgentsMD.Loaded || len(sk.Items) != 0 {
			t.Fatalf("scratch session leaked workspace knowledge: %+v", sk)
		}
		_, sys := env.sendOK(t, scratchSess, "k-scratch", "check scratch")
		assertSubstrs(t, "scratch L1", sys, nil, []string{"SCRATCH_AGENTS_FORBIDDEN", "scratch-sk", "SCRATCH_SKILL_FORBIDDEN"})

		noAgentsDir := realTempDir(t)
		writeKnowFile(t, filepath.Join(noAgentsDir, "CLAUDE.md"), "CLAUDE_IGNORED_CANARY\n")
		writeKnowFile(t, filepath.Join(noAgentsDir, "GEMINI.md"), "GEMINI_IGNORED_CANARY\n")
		writeKnowFile(t, filepath.Join(noAgentsDir, "sub", "AGENTS.md"), "SUBDIR_AGENTS_IGNORED\n")
		sessNoAgents := env.createID(t, "/api/sessions", map[string]any{"title": "NoRootAgents"})
		env.bindWS(t, "sessions", sessNoAgents, noAgentsDir)
		if sk := env.getSkills(t, "session_id="+sessNoAgents); sk.AgentsMD.Loaded {
			t.Fatalf("dir without root AGENTS.md must not load: %+v", sk.AgentsMD)
		}
		_, sys = env.sendOK(t, sessNoAgents, "k-noagents", "check no root agents")
		assertSubstrs(t, "no-root-agents L1", sys, nil, []string{"CLAUDE_IGNORED_CANARY", "GEMINI_IGNORED_CANARY", "SUBDIR_AGENTS_IGNORED"})
	})

	t.Run("bound_root_agents_truncation_missing_dedicated_no_fallback_and_unbind", func(t *testing.T) {
		projDir, dedDir, missingDir := realTempDir(t), realTempDir(t), realTempDir(t)
		writeKnowFile(t, filepath.Join(projDir, "AGENTS.md"), "PROJECT_FALLBACK_FORBIDDEN\n")
		writeKnowSkill(t, filepath.Join(projDir, ".agents", "skills"), "proj-sk", "PROJECT_SKILL_FORBIDDEN", false)
		projID := env.createID(t, "/api/projects", map[string]any{"name": "BoundKnowProj"})
		env.bindWS(t, "projects", projID, projDir)

		writeKnowFile(t, filepath.Join(dedDir, "AGENTS.md"), numberedLines("BOUND_ROOT_AGENTS_LINE_1", "bound-rule-line", 405))
		writeKnowFile(t, filepath.Join(dedDir, "CLAUDE.md"), "DED_CLAUDE_IGNORED\n")
		writeKnowFile(t, filepath.Join(dedDir, "GEMINI.md"), "DED_GEMINI_IGNORED\n")
		wsSkillPath := writeKnowSkill(t, filepath.Join(dedDir, ".agents", "skills"), "ws-sk", "WORKSPACE_SKILL_DESC", false)

		sessID := env.createID(t, "/api/sessions", map[string]any{"project_id": projID, "title": "DedicatedBound"})
		env.bindWS(t, "sessions", sessID, dedDir)
		sk := env.getSkills(t, "session_id="+sessID)
		if !sk.AgentsMD.Loaded || !sk.AgentsMD.Truncated || sk.AgentsMD.Lines != knowledge.MaxAgentsMDLines || sk.AgentsMD.TotalLines != 405 || sk.AgentsMD.Path != filepath.Join(dedDir, "AGENTS.md") ||
			len(sk.Items) != 1 || sk.Items[0].Name != "ws-sk" || sk.Items[0].Source != "workspace" || sk.Items[0].Path != wsSkillPath {
			t.Fatalf("bound skills/agents mismatch: %+v", sk)
		}
		_, sys := env.sendOK(t, sessID, "k-bound-1", "inspect bound")
		assertSubstrs(t, "bound L1", sys,
			[]string{"BOUND_ROOT_AGENTS_LINE_1", "bound-rule-line-400", `read("AGENTS.md", offset=401)`, "ws-sk [workspace]", wsSkillPath},
			[]string{"bound-rule-line-401", "DED_CLAUDE_IGNORED", "DED_GEMINI_IGNORED", "PROJECT_FALLBACK_FORBIDDEN", "proj-sk"},
		)

		sessMissing := env.createID(t, "/api/sessions", map[string]any{"project_id": projID, "title": "MissingDedicated"})
		env.bindWS(t, "sessions", sessMissing, missingDir)
		if err := os.RemoveAll(missingDir); err != nil {
			t.Fatal(err)
		}
		if skMiss := env.getSkills(t, "session_id="+sessMissing); skMiss.AgentsMD.Loaded || len(skMiss.Items) != 0 {
			t.Fatalf("missing dedicated dir must not fall back to project dir: %+v", skMiss)
		}
		_, sys = env.sendOK(t, sessMissing, "k-missing-ded", "check missing dedicated dir")
		assertSubstrs(t, "missing dedicated L1", sys, nil, []string{"PROJECT_FALLBACK_FORBIDDEN", "proj-sk", "PROJECT_SKILL_FORBIDDEN"})

		env.api.doJSON(t, http.MethodDelete, "/api/sessions/"+sessID+"/workspace", nil, http.StatusNoContent)
		_, sys = env.sendOK(t, sessID, "k-unbound-2", "after unbind")
		assertSubstrs(t, "unbound project-session L1", sys, []string{"PROJECT_FALLBACK_FORBIDDEN", "proj-sk"}, []string{"BOUND_ROOT_AGENTS_LINE_1", "ws-sk [workspace]", "WORKSPACE_SKILL_DESC"})

		sessSA := env.createID(t, "/api/sessions", map[string]any{"title": "StandaloneUnbind"})
		env.bindWS(t, "sessions", sessSA, dedDir)
		_, sys = env.sendOK(t, sessSA, "k-sa-1", "bound")
		assertSubstrs(t, "standalone bound L1", sys, []string{"BOUND_ROOT_AGENTS_LINE_1", "ws-sk [workspace]"}, nil)
		env.api.doJSON(t, http.MethodDelete, "/api/sessions/"+sessSA+"/workspace", nil, http.StatusNoContent)
		if skSA := env.getSkills(t, "session_id="+sessSA); skSA.AgentsMD.Loaded || len(skSA.Items) != 0 {
			t.Fatalf("standalone unbind must clear workspace knowledge: %+v", skSA)
		}
		_, sys = env.sendOK(t, sessSA, "k-sa-2", "unbound")
		assertSubstrs(t, "standalone unbound L1", sys, nil, []string{"BOUND_ROOT_AGENTS_LINE_1", "ws-sk [workspace]", "WORKSPACE_SKILL_DESC"})
	})
}

func TestKnowledgeFourSourceSkillsAndDeadScheme(t *testing.T) {
	t.Parallel()

	packZDir, packADir, wsDir := filepath.Join(realTempDir(t), "pack-z"), filepath.Join(realTempDir(t), "pack-a"), realTempDir(t)
	longDesc := strings.Repeat("d", knowledge.MaxSkillDescriptionRunes+40)
	env := newKnowEnv(t, knowEnvCfg{hostOpts: cli.HostOptions{KnowledgeConfig: knowledge.ModuleConfig{
		PackSkills: []knowledge.PackSkillSource{{PackID: "pack-z", Dir: packZDir}, {PackID: "pack-a", Dir: packADir}},
	}}})

	wsRoot, perRoot, binRoot := filepath.Join(wsDir, ".agents", "skills"), filepath.Join(env.home, "skills"), filepath.Join(env.home, "builtin", "skills")
	paths := make(map[string]string)
	for _, s := range []struct {
		key, root, name, desc string
		archived              bool
	}{
		{"wsShared", wsRoot, "shared-all", "WORKSPACE_WINS_ALL", false}, {"wsLong", wsRoot, "long-desc", longDesc, false}, {"wsArch", wsRoot, "archived-ws", "ARCHIVED_WS_DESC", true},
		{"perShared", perRoot, "shared-all", "PERSONAL_SHARED_ALL", false}, {"perOnly", perRoot, "personal-only", "PERSONAL_ONLY_DESC", false}, {"perArch", perRoot, "archived-personal", "ARCHIVED_PERSONAL_DESC", true},
		{"pzShared", packZDir, "shared-all", "PACK_Z_SHARED_ALL", false}, {"pzBuiltin", packZDir, "shared-pack-builtin", "PACK_Z_SHOULD_LOSE", false}, {"pzTie", packZDir, "pack-tie", "PACK_Z_TIE_LOSER", false},
		{"paShared", packADir, "shared-all", "PACK_A_SHARED_ALL", false}, {"paBuiltin", packADir, "shared-pack-builtin", "PACK_A_WINS_BUILTIN", false}, {"paTie", packADir, "pack-tie", "PACK_A_TIE_WINNER", false},
		{"biShared", binRoot, "shared-all", "BUILTIN_SHARED_ALL", false}, {"biPack", binRoot, "shared-pack-builtin", "BUILTIN_LOSES_TO_PACK", false}, {"biOnly", binRoot, "builtin-only", "BUILTIN_ONLY_DESC", false},
	} {
		paths[s.key] = writeKnowSkill(t, s.root, s.name, s.desc, s.archived)
	}
	sessID := env.createID(t, "/api/sessions", map[string]any{"title": "FourSourceSkills"})
	env.bindWS(t, "sessions", sessID, wsDir)

	byName := make(map[string]knowSkillItemDTO)
	for _, it := range env.getSkills(t, "session_id="+sessID).Items {
		if _, dup := byName[it.Name]; dup || strings.Contains(it.Path, "skill://") {
			t.Fatalf("invalid/duplicate skill entry: %+v", it)
		}
		byName[it.Name] = it
	}
	for _, tc := range []struct {
		name, source, desc, pathKey string
		archived                    bool
	}{
		{"shared-all", "workspace", "WORKSPACE_WINS_ALL", "wsShared", false}, {"long-desc", "workspace", longDesc, "wsLong", false},
		{"archived-ws", "workspace", "ARCHIVED_WS_DESC", "wsArch", true}, {"personal-only", "personal", "PERSONAL_ONLY_DESC", "perOnly", false},
		{"archived-personal", "personal", "ARCHIVED_PERSONAL_DESC", "perArch", true}, {"shared-pack-builtin", "pack:pack-a", "PACK_A_WINS_BUILTIN", "paBuiltin", false},
		{"pack-tie", "pack:pack-a", "PACK_A_TIE_WINNER", "paTie", false}, {"builtin-only", "builtin", "BUILTIN_ONLY_DESC", "biOnly", false},
	} {
		if got, ok := byName[tc.name]; !ok || got.Source != tc.source || got.Description != tc.desc || got.Archived != tc.archived || got.Path != paths[tc.pathKey] {
			t.Errorf("skill %q = %+v, want source=%q archived=%v path=%q", tc.name, got, tc.source, tc.archived, paths[tc.pathKey])
		}
	}

	env.queueTools(
		ctxToolCall{"tu_read_ws", "read", mustRawJSON(map[string]any{"path": paths["wsShared"]})},
		ctxToolCall{"tu_read_arch", "read", mustRawJSON(map[string]any{"path": paths["perArch"]})},
		ctxToolCall{"tu_dead_read", "read", mustRawJSON(map[string]any{"path": "skill://shared-all/SKILL.md"})},
		ctxToolCall{"tu_dead_write", "write", mustRawJSON(map[string]any{"path": "skill://shared-all/SKILL.md", "content": "nope"})},
		ctxToolCall{"tu_dead_edit", "edit", mustRawJSON(map[string]any{"path": "skill://shared-all/SKILL.md", "old_text": "a", "new_text": "b"})},
	)
	run, sys := env.sendOK(t, sessID, "k-4src", "read real skills and reject skill://")
	truncDesc := string([]rune(longDesc)[:knowledge.MaxSkillDescriptionRunes-3]) + "..."
	assertSubstrs(t, "4-source L1", sys,
		[]string{
			"shared-all [workspace] (" + paths["wsShared"] + "): WORKSPACE_WINS_ALL",
			"personal-only [personal] (" + paths["perOnly"] + "): PERSONAL_ONLY_DESC",
			"shared-pack-builtin [pack:pack-a] (" + paths["paBuiltin"] + "): PACK_A_WINS_BUILTIN",
			"pack-tie [pack:pack-a] (" + paths["paTie"] + "): PACK_A_TIE_WINNER",
			"builtin-only [builtin] (" + paths["biOnly"] + "): BUILTIN_ONLY_DESC",
			"long-desc [workspace] (" + paths["wsLong"] + "): " + truncDesc,
		},
		[]string{
			"PERSONAL_SHARED_ALL", "PACK_A_SHARED_ALL", "PACK_Z_SHARED_ALL", "BUILTIN_SHARED_ALL",
			"PACK_Z_TIE_LOSER", "BUILTIN_LOSES_TO_PACK", "archived-ws", "ARCHIVED_WS_DESC", "archived-personal", "ARCHIVED_PERSONAL_DESC", "skill://", longDesc,
		},
	)
	if strings.Count(sys, "- shared-all ") != 1 || utf8.RuneCountInString(truncDesc) != knowledge.MaxSkillDescriptionRunes {
		t.Fatalf("L0 dedup/truncation invariant failed: count=%d", strings.Count(sys, "- shared-all "))
	}
	acts := env.runActions(t, run.ID).Actions
	if len(acts) != 5 || acts[0].ResultIsError || !strings.Contains(acts[0].ResultContent, "Skill body for shared-all.") ||
		acts[1].ResultIsError || !strings.Contains(acts[1].ResultContent, "Skill body for archived-personal.") {
		t.Fatalf("real skill reads failed: %+v", acts)
	}
	for _, a := range acts[2:] {
		if !a.ResultIsError || (a.State != store.ActionStateBlocked && a.ResultMetadata["error_code"] != "invalid_arguments") {
			t.Errorf("%s(skill://...) must be blocked/invalid_arguments: %+v", a.ToolName, a)
		}
	}
}

func TestKnowledgeMemoryInheritanceIsolationAndL1Lock(t *testing.T) {
	t.Parallel()

	padTurn := strings.Repeat("decision-record-0123456789abcdef\n", 90)
	env := newKnowEnv(t, knowEnvCfg{replyPad: padTurn})
	projA, projB := env.createID(t, "/api/projects", map[string]any{"name": "ProjectA"}), env.createID(t, "/api/projects", map[string]any{"name": "ProjectB"})

	gPut := env.putMemoryOK(t, map[string]any{"scope": "global", "path": "MEMORY.md", "content": numberedLines("GLOBAL_LINE_001", "global-entry", 205)})
	env.putMemoryOK(t, map[string]any{"scope": "global", "path": "prefs.md", "content": "GLOBAL_TOPIC_PREFS_ON_DEMAND\n"})
	env.putMemoryOK(t, map[string]any{"scope": "project", "project_id": projA, "path": "MEMORY.md", "content": numberedLines("PROJA_HEAD_MARKER", "proja-byte-"+strings.Repeat("a", 400), 80)})
	env.putMemoryOK(t, map[string]any{"scope": "project", "project_id": projB, "path": "MEMORY.md", "content": "PROJB_ISOLATED_MEMORY\n"})

	sessA1 := env.createID(t, "/api/sessions", map[string]any{"project_id": projA, "title": "A1"})
	env.queueTools(
		ctxToolCall{"tu_mem_read_topic", "read", mustRawJSON(map[string]any{"path": "memory://global/prefs.md"})},
		ctxToolCall{"tu_mem_write_topic", "write", mustRawJSON(map[string]any{"path": "memory://project/topic.md", "content": "TOPIC_NOTE_FROM_MODEL\n"})},
		ctxToolCall{"tu_mem_edit_idx", "edit", mustRawJSON(map[string]any{"path": "memory://project/MEMORY.md", "old_text": "PROJA_HEAD_MARKER", "new_text": "PROJA_HEAD_MARKER\nMODEL_EDIT_V2"})},
	)
	runA1, sysA1Turn1 := env.sendOK(t, sessA1, "k-a1-t1", "read topic and update memory "+padTurn)
	assertSubstrs(t, "sessA1 turn 1 L1", sysA1Turn1,
		[]string{"GLOBAL_LINE_001", "global-entry-200", `read("memory://global/MEMORY.md", offset=201)`, "PROJA_HEAD_MARKER", `[Truncated memory://project/MEMORY.md at limit (200 lines / 25 KiB).`},
		[]string{"global-entry-201", "GLOBAL_TOPIC_PREFS_ON_DEMAND", "aaaa-080", "PROJB_ISOLATED_MEMORY", "MODEL_EDIT_V2"},
	)
	a1Acts := env.runActions(t, runA1.ID).Actions
	if len(a1Acts) != 3 || a1Acts[0].ResultIsError || !strings.Contains(a1Acts[0].ResultContent, "GLOBAL_TOPIC_PREFS_ON_DEMAND") || a1Acts[1].ResultIsError || a1Acts[2].ResultIsError {
		t.Fatalf("model memory actions failed: %+v", a1Acts)
	}
	if items := env.listMemory(t, "scope=project&project_id="+projA); len(items) != 2 || !items[0].IsIndex || items[1].Path != "topic.md" || items[1].IsIndex {
		t.Fatalf("projA memory list mismatch: %+v", items)
	}
	if items := env.listMemory(t, "scope=project&project_id="+projB); len(items) != 1 || items[0].Path != "MEMORY.md" {
		t.Fatalf("projB memory isolation broken: %+v", items)
	}

	gPut2 := env.putMemoryOK(t, map[string]any{"scope": "global", "path": "MEMORY.md", "content": "GLOBAL_HTTP_EDIT_V2\n", "expected_version": gPut.Version})
	writeKnowSkill(t, filepath.Join(env.home, "skills"), "late-skill", "LATE_SKILL_DESC", false)

	if _, sys := env.sendOK(t, sessA1, "k-a1-t2", "verify session L1 lock "+padTurn); sys != sysA1Turn1 {
		t.Fatal("Layer 1 cache broke mid-session after memory/skill mutations")
	}
	sessA2 := env.createID(t, "/api/sessions", map[string]any{"project_id": projA, "title": "A2"})
	_, sysA2 := env.sendOK(t, sessA2, "k-a2-t1", "new session inherits updates")
	assertSubstrs(t, "sessA2 turn 1 L1", sysA2, []string{"GLOBAL_HTTP_EDIT_V2", "MODEL_EDIT_V2", "late-skill [personal]"}, []string{"GLOBAL_LINE_001", "PROJB_ISOLATED_MEMORY"})

	dir1, dir2 := realTempDir(t), realTempDir(t)
	writeKnowFile(t, filepath.Join(dir1, "AGENTS.md"), "DIR1_BOUND_RULES\n")
	writeKnowFile(t, filepath.Join(dir2, "AGENTS.md"), "DIR2_SWITCHED_RULES\n")
	env.bindWS(t, "sessions", sessA1, dir1)
	_, sysD1 := env.sendOK(t, sessA1, "k-a1-t3", "rebind dir1 "+padTurn)
	assertSubstrs(t, "sessA1 after bind dir1", sysD1, []string{"DIR1_BOUND_RULES", "GLOBAL_HTTP_EDIT_V2", "MODEL_EDIT_V2", "late-skill [personal]"}, nil)

	env.bindWS(t, "sessions", sessA1, dir2)
	_, sysBeforeCompact := env.sendOK(t, sessA1, "k-a1-t4", "switch dir2")
	assertSubstrs(t, "sessA1 after switch dir2", sysBeforeCompact, []string{"DIR2_SWITCHED_RULES"}, []string{"DIR1_BOUND_RULES"})

	env.putMemoryOK(t, map[string]any{"scope": "global", "path": "MEMORY.md", "content": "GLOBAL_AFTER_COMPACT_V3\n", "expected_version": gPut2.Version})
	if _, sys := env.sendOK(t, sessA1, "k-a1-t5", "still locked before compact"); sys != sysBeforeCompact {
		t.Fatal("Layer 1 should remain locked before /compact")
	}

	rawComp, _ := env.api.doJSON(t, http.MethodPost, "/api/sessions/"+sessA1+"/compact", map[string]any{}, http.StatusOK)
	if comp := mustDecodeJSON[ctxTelCompactDTO](t, rawComp); !comp.Compacted {
		t.Fatalf("expected manual /compact to compact session, got %+v", comp)
	}
	_, sysPostComp := env.sendOK(t, sessA1, "k-a1-t6", "post-compact refreshes L1")
	assertSubstrs(t, "sessA1 after compact", sysPostComp, []string{"GLOBAL_AFTER_COMPACT_V3", "DIR2_SWITCHED_RULES"}, []string{"GLOBAL_HTTP_EDIT_V2"})

	projBDir1, projBDir2, dedBDir := realTempDir(t), realTempDir(t), realTempDir(t)
	writeKnowFile(t, filepath.Join(projBDir1, "AGENTS.md"), "PROJB_DEFAULT_V1\n")
	writeKnowFile(t, filepath.Join(projBDir2, "AGENTS.md"), "PROJB_DEFAULT_V2\n")
	writeKnowFile(t, filepath.Join(dedBDir, "AGENTS.md"), "PROJB_DEDICATED_FIXED\n")
	env.bindWS(t, "projects", projB, projBDir1)
	sessBInherit := env.createID(t, "/api/sessions", map[string]any{"project_id": projB, "title": "B-Inherit"})
	sessBDed := env.createID(t, "/api/sessions", map[string]any{"project_id": projB, "title": "B-Dedicated"})
	env.bindWS(t, "sessions", sessBDed, dedBDir)
	_, sysBI1 := env.sendOK(t, sessBInherit, "k-bi-1", "seed inherit")
	assertSubstrs(t, "sessBInherit V1", sysBI1, []string{"PROJB_ISOLATED_MEMORY", "PROJB_DEFAULT_V1"}, []string{"PROJA_HEAD_MARKER"})
	_, sysBDed1 := env.sendOK(t, sessBDed, "k-bd-1", "seed dedicated")
	assertSubstrs(t, "sessBDed V1", sysBDed1, []string{"PROJB_DEDICATED_FIXED"}, []string{"PROJB_DEFAULT_V1"})

	env.putMemoryOK(t, map[string]any{"scope": "project", "project_id": projB, "path": "MEMORY.md", "content": "PROJB_UPDATED_AFTER_WS\n", "expected_version": knowledge.ContentVersion([]byte("PROJB_ISOLATED_MEMORY\n"))})
	env.bindWS(t, "projects", projB, projBDir2)
	_, sysBI2 := env.sendOK(t, sessBInherit, "k-bi-2", "project rebind invalidates inheriting session")
	assertSubstrs(t, "sessBInherit V2", sysBI2, []string{"PROJB_DEFAULT_V2", "PROJB_UPDATED_AFTER_WS"}, []string{"PROJB_DEFAULT_V1"})
	if _, sys := env.sendOK(t, sessBDed, "k-bd-2", "project rebind preserves dedicated session"); sys != sysBDed1 {
		t.Fatal("project default workspace change must not invalidate dedicated-bound session L1 cache")
	}

	sessNoProj := env.createID(t, "/api/sessions", map[string]any{"title": "NoProject"})
	env.queueTools(
		ctxToolCall{"tu_noproj_write", "write", mustRawJSON(map[string]any{"path": "memory://project/x.md", "content": "nope"})},
		ctxToolCall{"tu_traversal", "read", mustRawJSON(map[string]any{"path": "memory://global/../projects/x.md"})},
		ctxToolCall{"tu_hidden", "write", mustRawJSON(map[string]any{"path": "memory://global/.secret.md", "content": "nope"})},
		ctxToolCall{"tu_non_md", "write", mustRawJSON(map[string]any{"path": "memory://global/note.txt", "content": "nope"})},
		ctxToolCall{"tu_global_ok", "write", mustRawJSON(map[string]any{"path": "memory://global/noproj.md", "content": "GLOBAL_OK\n"})},
	)
	runNP, _ := env.sendOK(t, sessNoProj, "k-np-1", "check projectless and invalid URIs")
	npActs := env.runActions(t, runNP.ID).Actions
	if len(npActs) != 5 || npActs[4].ResultIsError || !strings.Contains(npActs[0].ResultContent, "global") {
		t.Fatalf("unexpected projectless/invalid URI actions: %+v", npActs)
	}
	for i := range 4 {
		if !npActs[i].ResultIsError {
			t.Errorf("action[%d] %s should fail: %+v", i, npActs[i].ToolName, npActs[i])
		}
	}
}

func TestKnowledgeSecretGuardConflictDraftConcurrencyAndForget(t *testing.T) {
	t.Parallel()

	const (
		startupAuthSecret = "eri-startup-opaque-secret-9988776655"
		runtimeAuthSecret = "eri-runtime-bearer-secret-4433221100"
		regexSecret       = "ghp_1234567890abcdef1234567890abcdef1234"
		urlCredSecret     = "https://alice:SuperSecretPass99@db.internal:5432/eri"
		safeEnvDoc        = "Configure export OPENAI_API_KEY=${OPENAI_API_KEY} in your shell.\n"
	)

	env := newKnowEnv(t, knowEnvCfg{preSetup: func(home string) {
		authStore, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatalf("OpenAuthStore: %v", err)
		}
		if err := authStore.SetCredential("custom-prov", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: startupAuthSecret}); err != nil {
			t.Fatalf("SetCredential: %v", err)
		}
	}})
	assertAuthFilePerm0600(t, env.home)
	if err := env.host.Runtime.Auth().SetCredential("live-prov", model.AuthCredential{Type: model.AuthTypeBearer, Token: runtimeAuthSecret}); err != nil {
		t.Fatalf("SetCredential runtime: %v", err)
	}

	seed1 := env.putMemoryOK(t, map[string]any{"scope": "global", "path": "MEMORY.md", "content": "V1_SEED\nSAFE_LINE\n"})
	seed2 := env.putMemoryOK(t, map[string]any{"scope": "global", "path": "MEMORY.md", "content": "V2_CURRENT\nSAFE_LINE\n" + safeEnvDoc, "expected_version": seed1.Version})
	if !seed1.Created || seed2.Created || seed2.Version == seed1.Version {
		t.Fatalf("unexpected seed writes: v1=%+v v2=%+v", seed1, seed2)
	}

	t.Run("http_secret_hard_block_and_precedes_conflict_draft", func(t *testing.T) {
		for _, tc := range []struct {
			name, secret, wantRule string
			staleDraft             bool
		}{
			{"regex_ghp", regexSecret, "github_token", false}, {"regex_url_creds", urlCredSecret, "url_credentials", false},
			{"auth_startup_literal", startupAuthSecret, "known_secret", false}, {"auth_runtime_literal", runtimeAuthSecret, "known_secret", true},
		} {
			body := map[string]any{"scope": "global", "path": tc.name + ".md", "content": "note: " + tc.secret}
			if tc.staleDraft {
				body["path"], body["expected_version"], body["save_conflict_draft"] = "MEMORY.md", seed1.Version, true
			}
			errEnv, raw := env.doErr(t, http.MethodPut, "/api/memory/file", body, http.StatusUnprocessableEntity, server.ErrCodeSecretDetected)
			if errEnv.Error.Details["rule"] != tc.wantRule || strings.Contains(raw, tc.secret) {
				t.Errorf("%s rule=%v leaked=%v", tc.name, errEnv.Error.Details["rule"], strings.Contains(raw, tc.secret))
			}
		}
		if items := env.listMemory(t, "scope=global"); len(items) != 1 || items[0].Path != "MEMORY.md" || !items[0].IsIndex {
			t.Fatalf("secret rejection must not create files or conflict drafts: %+v", items)
		}
	})

	t.Run("tool_secret_hard_block_and_version_conflict_no_draft", func(t *testing.T) {
		sessID := env.createID(t, "/api/sessions", map[string]any{"title": "GuardAndConflict"})
		env.queueTools(
			ctxToolCall{"tu_sec_regex", "write", mustRawJSON(map[string]any{"path": "memory://global/leak1.md", "content": "tok=" + regexSecret})},
			ctxToolCall{"tu_sec_startup", "write", mustRawJSON(map[string]any{"path": "memory://global/leak2.md", "content": "k=" + startupAuthSecret})},
			ctxToolCall{"tu_sec_runtime", "edit", mustRawJSON(map[string]any{"path": "memory://global/MEMORY.md", "old_text": "SAFE_LINE", "new_text": "tok=" + runtimeAuthSecret})},
			ctxToolCall{"tu_stale_write", "write", mustRawJSON(map[string]any{"path": "memory://global/MEMORY.md", "content": "stale overwrite", "expected_version": seed1.Version})},
			ctxToolCall{"tu_stale_edit", "edit", mustRawJSON(map[string]any{"path": "memory://global/MEMORY.md", "old_text": "SAFE_LINE", "new_text": "EDITED", "expected_version": seed1.Version})},
		)
		run, _ := env.sendOK(t, sessID, "k-guard-1", "test secret guard and stale conflicts")
		acts := env.runActions(t, run.ID).Actions
		if len(acts) != 5 {
			t.Fatalf("expected 5 actions, got %d", len(acts))
		}
		for i, code := range []string{"secret_detected", "secret_detected", "secret_detected", "version_conflict", "version_conflict"} {
			if !acts[i].ResultIsError || acts[i].ResultMetadata["error_code"] != code {
				t.Errorf("action[%d] %s error=%v code=%q, want %q", i, acts[i].ToolName, acts[i].ResultIsError, acts[i].ResultMetadata["error_code"], code)
			}
			for _, sec := range []string{regexSecret, startupAuthSecret, runtimeAuthSecret} {
				if strings.Contains(acts[i].ResultContent, sec) {
					t.Errorf("action[%d] result leaked plaintext secret", i)
				}
			}
		}
		if acts[3].ResultMetadata["current_version"] != seed2.Version || len(env.listMemory(t, "scope=global")) != 1 {
			t.Fatalf("tool conflict mismatch: meta=%+v", acts[3].ResultMetadata)
		}
	})

	t.Run("http_409_conflict_and_save_conflict_draft", func(t *testing.T) {
		env.doErr(t, http.MethodPut, "/api/memory/file", map[string]any{"scope": "global", "path": "MEMORY.md", "content": "create collision", "create_only": true}, http.StatusConflict, server.ErrCodeConflict)
		noDraft, _ := env.doErr(t, http.MethodPut, "/api/memory/file", map[string]any{"scope": "global", "path": "MEMORY.md", "content": "human edit", "expected_version": seed1.Version}, http.StatusConflict, server.ErrCodeConflict)
		if noDraft.Error.Details["current_version"] != seed2.Version || !strings.Contains(fmt.Sprint(noDraft.Error.Details["current_content"]), "V2_CURRENT") || noDraft.Error.Details["conflict_draft_path"] != nil {
			t.Fatalf("409 without draft mismatch: %+v", noDraft.Error.Details)
		}
		withDraft, _ := env.doErr(t, http.MethodPut, "/api/memory/file", map[string]any{
			"scope": "global", "path": "MEMORY.md", "content": "HUMAN_DRAFT_CONTENT\n", "expected_version": seed1.Version, "save_conflict_draft": true,
		}, http.StatusConflict, server.ErrCodeConflict)
		draftPath, _ := withDraft.Error.Details["conflict_draft_path"].(string)
		if !strings.HasPrefix(draftPath, "MEMORY.conflict-") || !strings.HasSuffix(draftPath, ".md") {
			t.Fatalf("unexpected conflict_draft_path=%q", draftPath)
		}
		rawDraft, _ := env.api.doJSON(t, http.MethodGet, "/api/memory/file?scope=global&path="+url.QueryEscape(draftPath), nil, http.StatusOK)
		if got := mustDecodeJSON[knowMemDTO](t, rawDraft); got.Content != "HUMAN_DRAFT_CONTENT\n" {
			t.Fatalf("conflict draft content = %q", got.Content)
		}
		env.api.doJSON(t, http.MethodDelete, "/api/memory/file?scope=global&path="+url.QueryEscape(draftPath)+"&expected_version="+url.QueryEscape(knowledge.ContentVersion([]byte("HUMAN_DRAFT_CONTENT\n"))), nil, http.StatusNoContent)
	})

	t.Run("concurrent_put_get_race_single_winner", func(t *testing.T) {
		const writers, readers = 8, 4
		raceSeed := env.putMemoryOK(t, map[string]any{"scope": "global", "path": "race.md", "content": "RACE_INITIAL\n"})
		start, client := make(chan struct{}), &http.Client{Timeout: 10 * time.Second}
		var (
			wg              sync.WaitGroup
			resMu           sync.Mutex
			wins, conflicts int
			winBody         string
			errs            []string
		)
		for i := range writers + readers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if idx < writers {
					body := fmt.Sprintf("RACE_WINNER_%d\n", idx)
					req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, env.baseURL+"/api/memory/file", bytes.NewReader(mustRawJSON(map[string]any{"scope": "global", "path": "race.md", "content": body, "expected_version": raceSeed.Version})))
					req.Header.Set("Content-Type", "application/json")
					resp, err := client.Do(req)
					resMu.Lock()
					defer resMu.Unlock()
					if err != nil {
						errs = append(errs, fmt.Sprintf("w%d: %v", idx, err))
						return
					}
					_ = resp.Body.Close()
					switch resp.StatusCode {
					case http.StatusOK:
						wins, winBody = wins+1, body
					case http.StatusConflict:
						conflicts++
					default:
						errs = append(errs, fmt.Sprintf("w%d status=%d", idx, resp.StatusCode))
					}
					return
				}
				resp, err := client.Get(env.baseURL + "/api/memory/file?scope=global&path=race.md")
				if err != nil {
					resMu.Lock()
					errs = append(errs, fmt.Sprintf("r%d: %v", idx, err))
					resMu.Unlock()
					return
				}
				defer func() { _ = resp.Body.Close() }()
				var f knowMemDTO
				if err := json.NewDecoder(resp.Body).Decode(&f); err != nil || resp.StatusCode != http.StatusOK || (f.Content != "RACE_INITIAL\n" && !strings.HasPrefix(f.Content, "RACE_WINNER_")) {
					resMu.Lock()
					errs = append(errs, fmt.Sprintf("r%d status=%d content=%q err=%v", idx, resp.StatusCode, f.Content, err))
					resMu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if len(errs) > 0 || wins != 1 || conflicts != writers-1 {
			t.Fatalf("race outcome wins=%d conflicts=%d errs=%v", wins, conflicts, errs)
		}
		rawFinal, _ := env.api.doJSON(t, http.MethodGet, "/api/memory/file?scope=global&path=race.md", nil, http.StatusOK)
		if final := mustDecodeJSON[knowMemDTO](t, rawFinal); final.Content != winBody {
			t.Fatalf("final race.md=%q, want %q", final.Content, winBody)
		}
		env.api.doJSON(t, http.MethodDelete, "/api/memory/file?scope=global&path=race.md&expected_version="+url.QueryEscape(knowledge.ContentVersion([]byte(winBody))), nil, http.StatusNoContent)
	})

	t.Run("true_delete_forgetting_and_zero_residual_files", func(t *testing.T) {
		env.doErr(t, http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md", nil, http.StatusBadRequest, server.ErrCodeInvalidInput)
		env.doErr(t, http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md&expected_version="+url.QueryEscape(seed1.Version), nil, http.StatusConflict, server.ErrCodeConflict)
		env.api.doJSON(t, http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md&expected_version="+url.QueryEscape(seed2.Version), nil, http.StatusNoContent)
		env.doErr(t, http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md", nil, http.StatusNotFound, server.ErrCodeNotFound)
		if items := env.listMemory(t, "scope=global"); len(items) != 0 {
			t.Fatalf("global memory list after delete = %+v, want empty", items)
		}
		if err := filepath.WalkDir(filepath.Join(env.home, "memory"), func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			t.Errorf("unexpected residual file under memory/: %s", p)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		freshSess := env.createID(t, "/api/sessions", map[string]any{"title": "PostForget"})
		_, sys := env.sendOK(t, freshSess, "k-post-forget", "verify forgotten memory absent")
		assertSubstrs(t, "post-forget L1", sys, nil, []string{"V2_CURRENT", "SAFE_LINE", "FORGOTTEN.md"})
	})
}
