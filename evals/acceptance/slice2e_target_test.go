//go:build eval

package acceptance_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

type jsonObj = map[string]any

func TestAcceptance_A5_Slice2EKnowledge(t *testing.T) {
	harness.RequireTarget(t, "2e")

	t.Run("capabilities_declares_knowledge_module", func(t *testing.T) {
		_, home, srv := startKnowledgeEnv(t, harness.HomeConfig{})
		if caps := srv.Capabilities(t); !slices.Contains(caps.Modules, "pkg/modules/knowledge") {
			t.Errorf("GET /api/capabilities modules=%v missing %q", caps.Modules, "pkg/modules/knowledge")
		}
		if items := listMemory(t, srv, "scope=global"); len(items) != 0 {
			t.Errorf("expected empty initial global memory list, got %+v", items)
		}
		_ = getSkills(t, srv, "")
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("workspace_agents_md_and_skills_bind_unbind_and_isolation", func(t *testing.T) {
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{})
		// Plant sentinel files in eri serve's CWD to catch accidental relative-path fallback.
		writeRelFile(t, home.WorkDir, "AGENTS.md", "CWD_FORBIDDEN_CANARY\n")
		writeSkillFile(t, filepath.Join(home.WorkDir, ".agents", "skills"), "cwd-skill", "CWD_SKILL_FORBIDDEN_DESC", false)

		sessScratch := srv.CreateSession(t, home.ModelRef)
		var scratchWS struct {
			Bound    bool   `json:"bound"`
			Source   string `json:"source"`
			RootPath string `json:"root_path"`
		}
		if st, raw := srv.DoJSON(t, http.MethodGet, "/api/sessions/"+sessScratch+"/workspace", nil, &scratchWS); st != http.StatusOK || scratchWS.Bound || scratchWS.Source != "scratch" || scratchWS.RootPath == "" {
			t.Fatalf("GET scratch workspace status=%d got=%+v body=%s", st, scratchWS, string(raw))
		}
		assertPathUnder(t, home.HomeDir, scratchWS.RootPath)
		writeRelFile(t, scratchWS.RootPath, "AGENTS.md", "SCRATCH_AGENTS_FORBIDDEN_CANARY\n")
		writeSkillFile(t, filepath.Join(scratchWS.RootPath, ".agents", "skills"), "scratch-skill", "SCRATCH_SKILL_FORBIDDEN_DESC", false)
		if sk := getSkills(t, srv, "session_id="+sessScratch); sk.AgentsMD.Loaded || hasSkill(sk.Items, "scratch-skill") || hasSkill(sk.Items, "cwd-skill") {
			t.Errorf("unbound scratch session must not load AGENTS.md or skills: %+v", sk)
		}
		assertOmitsAll(t, "scratch Layer 1", runTurnLayer1(t, srv, llm, sessScratch, "check scratch isolation", "Scratch ok."),
			"SCRATCH_AGENTS_FORBIDDEN_CANARY", "scratch-skill", "SCRATCH_SKILL_FORBIDDEN_DESC", "CWD_FORBIDDEN_CANARY", "cwd-skill")

		dirNoAgents := t.TempDir()
		writeRelFile(t, dirNoAgents, "CLAUDE.md", "CLAUDE_FALLBACK_FORBIDDEN_CANARY\n")
		writeRelFile(t, dirNoAgents, "GEMINI.md", "GEMINI_FALLBACK_FORBIDDEN_CANARY\n")
		writeRelFile(t, dirNoAgents, "nested/AGENTS.md", "SUBDIR_AGENTS_FORBIDDEN_CANARY\n")
		sessNoAgents := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessNoAgents, dirNoAgents)
		if sk := getSkills(t, srv, "session_id="+sessNoAgents); sk.AgentsMD.Loaded {
			t.Errorf("dir without root AGENTS.md must not load fallback/subdir rules: %+v", sk.AgentsMD)
		}
		assertOmitsAll(t, "no-AGENTS Layer 1", runTurnLayer1(t, srv, llm, sessNoAgents, "check no AGENTS.md fallback", "No agents ok."),
			"CLAUDE_FALLBACK_FORBIDDEN_CANARY", "GEMINI_FALLBACK_FORBIDDEN_CANARY", "SUBDIR_AGENTS_FORBIDDEN_CANARY", "CWD_FORBIDDEN_CANARY")

		dirBound := t.TempDir()
		writeRelFile(t, dirBound, "AGENTS.md", "BOUND_ROOT_AGENTS_CANARY_2E\n")
		writeRelFile(t, dirBound, "CLAUDE.md", "BOUND_CLAUDE_IGNORED_CANARY\n")
		writeRelFile(t, dirBound, "nested/AGENTS.md", "BOUND_SUBDIR_IGNORED_CANARY\n")
		wsSkillPath := writeSkillFile(t, filepath.Join(dirBound, ".agents", "skills"), "ws-only-skill", "WORKSPACE_ONLY_SKILL_DESC_2E", false)

		sessBound := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessBound, dirBound)
		boundSkills := getSkills(t, srv, "session_id="+sessBound)
		if !boundSkills.AgentsMD.Loaded || !sameCleanPath(boundSkills.AgentsMD.Path, filepath.Join(dirBound, "AGENTS.md")) {
			t.Errorf("bound agents_md=%+v, want loaded root AGENTS.md", boundSkills.AgentsMD)
		}
		assertSingleSkill(t, "bound skills", boundSkills.Items, "ws-only-skill", "workspace", "WORKSPACE_ONLY_SKILL_DESC_2E", wsSkillPath, false)
		l1Bound := runTurnLayer1(t, srv, llm, sessBound, "check bound rules and skill", "Bound ok.")
		assertContainsAll(t, "bound Layer 1", l1Bound, "BOUND_ROOT_AGENTS_CANARY_2E")
		assertSkillL0Entry(t, "bound Layer 1", l1Bound, "ws-only-skill", "workspace", "WORKSPACE_ONLY_SKILL_DESC_2E", wsSkillPath)
		assertOmitsAll(t, "bound Layer 1", l1Bound, "BOUND_CLAUDE_IGNORED_CANARY", "BOUND_SUBDIR_IGNORED_CANARY", "CWD_FORBIDDEN_CANARY")

		// ClassifyCall blocks unsupported skill:// before Execute, so CompletionChecker does not retry.
		sessSkillRead := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessSkillRead, dirBound)
		_, skillActs := runToolTurn(t, srv, llm, sessSkillRead, "read real skill and reject legacy scheme", 1200, []harness.MockToolCall{
			mkCall("call_skill_real_read", "read", jsonObj{"path": wsSkillPath}),
			mkCall("call_skill_dead_uri", "read", jsonObj{"path": "skill://ws-only-skill/SKILL.md"}),
		}, "Loaded real skill and rejected legacy scheme.")
		if skillActs[0].ResultIsError || !strings.Contains(skillActs[0].ResultContent, "# ws-only-skill") {
			t.Errorf("read(real skill path) failed: %+v", skillActs[0])
		}
		lowSkillErr := strings.ToLower(skillActs[1].ResultContent + " " + skillActs[1].ErrorMessage)
		blockedForScheme := skillActs[1].State == "BLOCKED" && strings.Contains(lowSkillErr, "skill") && hasAnySubstr(lowSkillErr, "unsupported", "invalid", "scheme", "uri")
		if !skillActs[1].ResultIsError || (!blockedForScheme && skillActs[1].ResultMetadata["error_code"] != "invalid_arguments") {
			t.Errorf("read(skill://...) must be rejected as unsupported URI/invalid_arguments: %+v", skillActs[1])
		}

		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/sessions/"+sessBound+"/workspace", nil, nil); st != http.StatusNoContent {
			t.Fatalf("DELETE session workspace status=%d body=%s, want 204", st, string(raw))
		}
		if sk := getSkills(t, srv, "session_id="+sessBound); sk.AgentsMD.Loaded || hasSkill(sk.Items, "ws-only-skill") {
			t.Errorf("unbound session still exposes previous AGENTS.md or project skill: %+v", sk)
		}
		assertOmitsAll(t, "post-unbind Layer 1", runTurnLayer1(t, srv, llm, sessBound, "check after unbind", "Unbound ok."),
			"BOUND_ROOT_AGENTS_CANARY_2E", "ws-only-skill", "WORKSPACE_ONLY_SKILL_DESC_2E", "CWD_FORBIDDEN_CANARY")

		// Invariant #3: missing dedicated workspace (Bound && !DirReady) skips rules/skills with zero fallback.
		projDir, dedicatedDir := t.TempDir(), t.TempDir()
		writeRelFile(t, projDir, "AGENTS.md", "PROJ_DEFAULT_WS_CANARY\n")
		writeSkillFile(t, filepath.Join(projDir, ".agents", "skills"), "proj-default-skill", "PROJ_DEFAULT_SKILL_DESC", false)
		writeRelFile(t, dedicatedDir, "AGENTS.md", "DEDICATED_WS_CANARY\n")
		writeSkillFile(t, filepath.Join(dedicatedDir, ".agents", "skills"), "dedicated-skill", "DEDICATED_SKILL_DESC", false)
		projMissing := mustCreateID(t, srv, "/api/projects", jsonObj{"name": "Missing Dedicated Dir Project"})
		if st, raw := srv.DoJSON(t, http.MethodPut, "/api/projects/"+projMissing+"/workspace", jsonObj{"root_path": projDir}, nil); st != http.StatusOK {
			t.Fatalf("PUT project workspace status=%d body=%s", st, string(raw))
		}
		sessMissing := mustCreateID(t, srv, "/api/sessions", jsonObj{"project_id": projMissing, "active_model": home.ModelRef})
		srv.BindSessionWorkspace(t, sessMissing, dedicatedDir)
		if err := os.RemoveAll(dedicatedDir); err != nil {
			t.Fatalf("remove dedicatedDir: %v", err)
		}
		if sk := getSkills(t, srv, "session_id="+sessMissing); sk.AgentsMD.Loaded || hasSkill(sk.Items, "dedicated-skill") || hasSkill(sk.Items, "proj-default-skill") || hasSkill(sk.Items, "cwd-skill") {
			t.Errorf("Bound&&!DirReady session fell back to project/cwd rules or skills: %+v", sk)
		}
		assertOmitsAll(t, "missing-dir Layer 1", runTurnLayer1(t, srv, llm, sessMissing, "check missing dedicated dir zero fallback", "Skipped missing dir."),
			"DEDICATED_WS_CANARY", "PROJ_DEFAULT_WS_CANARY", "CWD_FORBIDDEN_CANARY", "dedicated-skill", "proj-default-skill", "cwd-skill")

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("four_source_skills_real_paths_override_archived_and_builtin_idempotent", func(t *testing.T) {
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{})
		builtinDir := filepath.Join(home.HomeDir, "builtin", "skills")
		if info, err := os.Stat(builtinDir); err != nil || !info.IsDir() {
			t.Fatalf("expected <HomeDir>/builtin/skills/ directory after startup: err=%v", err)
		}
		snap1 := snapshotDirFiles(t, builtinDir)
		if len(snap1) == 0 {
			t.Log("builtin/skills has no embedded factory assets yet; verifying startup dir creation and stale-orphan pruning")
		}
		backdate := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
		for rel := range snap1 {
			if err := os.Chtimes(filepath.Join(builtinDir, filepath.FromSlash(rel)), backdate, backdate); err != nil {
				t.Fatalf("chtimes %s: %v", rel, err)
			}
		}
		snap1 = snapshotDirFiles(t, builtinDir)
		orphanPath := writeSkillFile(t, builtinDir, "stale-orphan", "ORPHAN_MUST_BE_PRUNED", false)
		srv.Stop()

		srv = harness.StartServer(t, home)
		assertNotExists(t, "stale builtin orphan", orphanPath)
		snap2 := snapshotDirFiles(t, builtinDir)
		if len(snap1) != len(snap2) {
			t.Errorf("builtin/skills file count drifted across restart: before=%d after=%d", len(snap1), len(snap2))
		}
		for rel, f1 := range snap1 {
			if f2, ok := snap2[rel]; !ok || !bytes.Equal(f1.Body, f2.Body) || !f1.ModTime.Equal(f2.ModTime) {
				t.Errorf("builtin/skills/%s not idempotent across restart", rel)
			}
		}

		var overlapName, builtinDesc, builtinPath string
		for _, item := range getSkills(t, srv, "").Items {
			if item.Source == "builtin" && !item.Archived {
				overlapName, builtinDesc, builtinPath = item.Name, item.Description, item.Path
				assertPathUnder(t, builtinDir, item.Path)
				break
			}
		}
		if overlapName == "" {
			overlapName, builtinDesc = "overlap-skill", "BUILTIN_OVERLAP_DESC_2E"
			builtinPath = writeSkillFile(t, builtinDir, overlapName, builtinDesc, false)
			assertSingleSkill(t, "builtin skills", getSkills(t, srv, "").Items, overlapName, "builtin", builtinDesc, builtinPath, false)
		}
		assertSkillL0Entry(t, "builtin Layer 1", runTurnLayer1(t, srv, llm, srv.CreateSession(t, home.ModelRef), "inspect builtin skill L0", "Builtin ok."), overlapName, "builtin", builtinDesc, builtinPath)

		personalPath := writeSkillFile(t, filepath.Join(home.HomeDir, "skills"), overlapName, "PERSONAL_OVERLAP_DESC_2E", false)
		archivedPath := writeSkillFile(t, filepath.Join(home.HomeDir, "skills"), "archived-skill", "ARCHIVED_SKILL_DESC_2E", true)
		personalSkills := getSkills(t, srv, "")
		assertSingleSkill(t, "personal override", personalSkills.Items, overlapName, "personal", "PERSONAL_OVERLAP_DESC_2E", personalPath, false)
		assertSingleSkill(t, "archived personal", personalSkills.Items, "archived-skill", "personal", "ARCHIVED_SKILL_DESC_2E", archivedPath, true)
		l1Personal := runTurnLayer1(t, srv, llm, srv.CreateSession(t, home.ModelRef), "inspect personal skill L0", "Personal ok.")
		assertSkillL0Entry(t, "personal Layer 1", l1Personal, overlapName, "personal", "PERSONAL_OVERLAP_DESC_2E", personalPath)
		assertOmitsAll(t, "personal Layer 1", l1Personal, "archived-skill", "ARCHIVED_SKILL_DESC_2E", builtinPath, cleanEvalPath(builtinPath))
		if builtinDesc != "" && builtinDesc != "PERSONAL_OVERLAP_DESC_2E" {
			assertOmitsAll(t, "personal Layer 1 builtin desc", l1Personal, builtinDesc)
		}

		wsDir := t.TempDir()
		wsPath := writeSkillFile(t, filepath.Join(wsDir, ".agents", "skills"), overlapName, "WORKSPACE_OVERLAP_DESC_2E", false)
		sessWS := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessWS, wsDir)
		assertSingleSkill(t, "workspace override", getSkills(t, srv, "session_id="+sessWS).Items, overlapName, "workspace", "WORKSPACE_OVERLAP_DESC_2E", wsPath, false)
		l1WS := runTurnLayer1(t, srv, llm, sessWS, "inspect workspace skill L0", "Workspace ok.")
		assertSkillL0Entry(t, "workspace Layer 1", l1WS, overlapName, "workspace", "WORKSPACE_OVERLAP_DESC_2E", wsPath)
		assertOmitsAll(t, "workspace Layer 1", l1WS, "PERSONAL_OVERLAP_DESC_2E", personalPath, cleanEvalPath(personalPath), builtinPath, cleanEvalPath(builtinPath), "archived-skill", "ARCHIVED_SKILL_DESC_2E")

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("layered_memory_project_isolation_truncation_and_layer1_session_lock", func(t *testing.T) {
		// W=32000, MaxOutput=4096 => T1=T2=23904, Tier2 tail=4780; avoids accidental auto-compact while enabling /compact.
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{ContextWindow: 32000, MaxOutput: 4096})
		newProjSess := func(pid string) string {
			return mustCreateID(t, srv, "/api/sessions", jsonObj{"project_id": pid, "active_model": home.ModelRef})
		}
		projA := mustCreateID(t, srv, "/api/projects", jsonObj{"name": "Knowledge Project A"})
		projB := mustCreateID(t, srv, "/api/projects", jsonObj{"name": "Knowledge Project B"})
		assertAPIError(t, srv, http.MethodGet, "/api/memory?scope=project&project_id=prj_000000000000000000000000", nil, http.StatusNotFound, "not_found")
		assertAPIError(t, srv, http.MethodGet, "/api/memory/file?scope=global&path=notes.txt", nil, http.StatusBadRequest, "invalid_input")
		assertAPIError(t, srv, http.MethodGet, "/api/memory/file?scope=global&path=../escape.md", nil, http.StatusBadRequest, "invalid_input")

		rGlobal := mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "MEMORY.md", "content": makeOver200LinesMemory("GLOBAL_MEM_HEAD_CANARY_2E", "global-line", "GLOBAL_MEM_TAIL_TRUNCATED_CANARY_2E")})
		mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "topic.md", "content": "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY\n"})
		mustPutMemory(t, srv, jsonObj{"scope": "project", "project_id": projA, "path": "MEMORY.md", "content": "PROJ_A_MEM_INITIAL_CANARY_2E\n"})
		projB25Body, projBKept, projBDrop, projBNext := makeOver25KiBMemory("PROJ_B_MEM_HEAD_CANARY_2E", "projb", "PROJ_B_MEM_25K_TAIL_TRUNCATED_CANARY_2E")
		rProjB := mustPutMemory(t, srv, jsonObj{"scope": "project", "project_id": projB, "path": "MEMORY.md", "content": projB25Body})

		sessA1, sessB1 := newProjSess(projA), newProjSess(projB)
		l1A1Turn1, actsA1 := runToolTurn(t, srv, llm, sessA1, "write project notes and edit project MEMORY.md", 1500, []harness.MockToolCall{
			mkCall("call_mem_write_a", "write", jsonObj{"path": "memory://project/notes.md", "content": "PROJ_A_NOTES_V1_CANARY\n"}),
			mkCall("call_mem_edit_a", "edit", jsonObj{"path": "memory://project/MEMORY.md", "old_text": "PROJ_A_MEM_INITIAL_CANARY_2E", "new_text": "PROJ_A_MEM_INITIAL_CANARY_2E\nPROJ_A_MEM_UPDATED_BY_TOOL_CANARY"}),
		}, "Updated project A memory.")
		if actsA1[0].ResultIsError || actsA1[1].ResultIsError {
			t.Fatalf("sessA1 memory tool run failed: actions=%+v", actsA1)
		}
		assertContainsAll(t, "sessA1 turn1 Layer 1", l1A1Turn1, "GLOBAL_MEM_HEAD_CANARY_2E", "global-line-200", "PROJ_A_MEM_INITIAL_CANARY_2E")
		assertOmitsAll(t, "sessA1 turn1 Layer 1", l1A1Turn1, "global-line-201", "GLOBAL_MEM_TAIL_TRUNCATED_CANARY_2E", "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY", "PROJ_B_MEM_HEAD_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY", "PROJ_A_NOTES_V1_CANARY")
		assertScopedTruncationHint(t, "sessA1 >200-line global MEMORY.md", l1A1Turn1, "GLOBAL_MEM_HEAD_CANARY_2E", "PROJ_A_MEM_INITIAL_CANARY_2E", "global-line-200", 201)

		// Same session must keep Layer 1 byte-identical after tool writes so Prompt Cache stays intact.
		if runTurnLayer1(t, srv, llm, sessA1, "confirm Layer 1 cache lock", "Still locked.") != l1A1Turn1 {
			t.Errorf("sessA1 Turn 2 Layer 1 mutated after tool memory write")
		}

		sessA2 := newProjSess(projA)
		l1A2, readActs := runToolTurn(t, srv, llm, sessA2, "read project notes and global topic", 1400, []harness.MockToolCall{
			mkCall("call_read_proj_a", "read", jsonObj{"path": "memory://project/notes.md"}),
			mkCall("call_read_global_topic", "read", jsonObj{"path": "memory://global/topic.md"}),
		}, "Read project notes and global topic.")
		assertMemoryReadOK(t, "read(memory://project/notes.md)", readActs[0], "PROJ_A_NOTES_V1_CANARY\n", "PROJ_B_NOTES_V1_CANARY")
		assertMemoryReadOK(t, "read(memory://global/topic.md)", readActs[1], "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY\n", "")
		assertContainsAll(t, "new session sessA2 Layer 1", l1A2, "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")
		assertOmitsAll(t, "new session sessA2 Layer 1", l1A2, "PROJ_A_NOTES_V1_CANARY", "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY", "PROJ_B_MEM_HEAD_CANARY_2E")
		// Invariant #5: two fresh sessions under identical state must assemble byte-identical Layer 1.
		if runTurnLayer1(t, srv, llm, newProjSess(projA), "verify cross-session Layer 1 determinism", "Deterministic.") != l1A2 {
			t.Errorf("cross-session Layer 1 mismatch (dynamic timestamp or session ID leaked into Layer 1)")
		}

		l1B1, actsB1 := runToolTurn(t, srv, llm, sessB1, "read project A notes from project B", 1400, []harness.MockToolCall{
			mkCall("call_mem_cross_proj", "read", jsonObj{"path": "memory://project/notes.md"}),
		}, "Blocked: notes.md not found in project B.", "Confirmed project B isolation.")
		if !actsB1[0].ResultIsError || actsB1[0].ResultMetadata["error_code"] != "not_found" || strings.Contains(actsB1[0].ResultContent, "PROJ_A_NOTES_V1_CANARY") {
			t.Errorf("project B cross-project read must fail with not_found and zero leak: %+v", actsB1[0])
		}
		assertContainsAll(t, "sessB1 Layer 1", l1B1, "GLOBAL_MEM_HEAD_CANARY_2E", "PROJ_B_MEM_HEAD_CANARY_2E", projBKept)
		assertOmitsAll(t, "sessB1 Layer 1", l1B1, "PROJ_A_MEM_INITIAL_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY", "PROJ_A_NOTES_V1_CANARY", "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY", projBDrop, "PROJ_B_MEM_25K_TAIL_TRUNCATED_CANARY_2E")
		assertScopedTruncationHint(t, "sessB1 >25KiB project MEMORY.md", l1B1, "PROJ_B_MEM_HEAD_CANARY_2E", "GLOBAL_MEM_HEAD_CANARY_2E", projBKept, projBNext)

		l1B1Write, writeBActs := runToolTurn(t, srv, llm, sessB1, "write project B notes", 1400, []harness.MockToolCall{
			mkCall("call_mem_write_b", "write", jsonObj{"path": "memory://project/notes.md", "content": "PROJ_B_NOTES_V1_CANARY\n"}),
		}, "Wrote project B notes.")
		if writeBActs[0].ResultIsError || l1B1Write != l1B1 {
			t.Errorf("sessB1 write notes failed or mutated Layer 1: act=%+v", writeBActs[0])
		}
		assertFileEquals(t, filepath.Join(home.HomeDir, "memory", "projects", projA, "notes.md"), "PROJ_A_NOTES_V1_CANARY\n")
		assertFileEquals(t, filepath.Join(home.HomeDir, "memory", "projects", projB, "notes.md"), "PROJ_B_NOTES_V1_CANARY\n")
		_, readBActs := runToolTurn(t, srv, llm, sessB1, "read project B notes", 1400, []harness.MockToolCall{mkCall("call_read_proj_b", "read", jsonObj{"path": "memory://project/notes.md"})}, "Read project B notes.")
		assertMemoryReadOK(t, "sessB1 read own notes", readBActs[0], "PROJ_B_NOTES_V1_CANARY\n", "PROJ_A_NOTES_V1_CANARY")
		_, readAAgain := runToolTurn(t, srv, llm, sessA2, "re-read project A notes after B wrote", 1400, []harness.MockToolCall{mkCall("call_read_proj_a_again", "read", jsonObj{"path": "memory://project/notes.md"})}, "Re-read project A notes.")
		assertMemoryReadOK(t, "sessA2 read own notes after B write", readAAgain[0], "PROJ_A_NOTES_V1_CANARY\n", "PROJ_B_NOTES_V1_CANARY")

		_, noProjActs := runToolTurn(t, srv, llm, srv.CreateSession(t, home.ModelRef), "try project memory without project", 1200, []harness.MockToolCall{
			mkCall("call_mem_noproj", "read", jsonObj{"path": "memory://project/notes.md"}),
		}, "Blocked: no project attached; use global memory.", "Confirmed projectless session error.")
		lowNoProj := strings.ToLower(noProjActs[0].ResultContent)
		if !noProjActs[0].ResultIsError || noProjActs[0].ResultMetadata["error_code"] == "capability_unavailable" || !strings.Contains(lowNoProj, "global") ||
			!hasAnySubstr(lowNoProj, "no project", "without a project", "not attached", "not associated", "not bound", "unbound", "project_id", "requires a project", "project-scoped", "无归属", "未关联", "无项目", "没有项目") {
			t.Errorf("projectless read(memory://project/...) must report missing project and guide to global: %+v", noProjActs[0])
		}

		wsRebind := t.TempDir()
		writeRelFile(t, wsRebind, "AGENTS.md", "REBIND_REFRESH_AGENTS_CANARY_2E\n")
		srv.BindSessionWorkspace(t, sessA1, wsRebind)
		l1AfterRebind := runTurnLayer1(t, srv, llm, sessA1, "verify rebind refreshes Layer 1", "Rebound.")
		if l1AfterRebind == l1A1Turn1 {
			t.Errorf("workspace rebind failed to refresh sessA1 Layer 1")
		}
		assertContainsAll(t, "post-rebind Layer 1", l1AfterRebind, "REBIND_REFRESH_AGENTS_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")

		var curProjA struct{ Content, Version string }
		if st, raw := srv.DoJSON(t, http.MethodGet, "/api/memory/file?scope=project&project_id="+url.QueryEscape(projA)+"&path=MEMORY.md", nil, &curProjA); st != http.StatusOK {
			t.Fatalf("GET project A MEMORY.md status=%d body=%s", st, string(raw))
		}
		mustPutMemory(t, srv, jsonObj{"scope": "project", "project_id": projA, "path": "MEMORY.md", "content": curProjA.Content + "\nPROJ_A_MEM_POST_COMPACT_CANARY_2E\n", "expected_version": curProjA.Version})
		padText := strings.Repeat("compact-padding-line-0123456789abcdef\n", 260)
		for i, pt := range []int{6000, 11000} {
			reqStart := len(llm.Requests())
			llm.Enqueue(harness.ScriptStep{Text: fmt.Sprintf("Ack pad %d:\n%s", i+1, padText), PromptTokens: pt})
			if r, _ := srv.SendAndWaitRun(t, sessA1, fmt.Sprintf("Pad turn %d:\n%s", i+1, padText), 20*time.Second); r.Status != "completed" {
				t.Fatalf("pad turn %d status=%s err=%s", i+1, r.Status, r.ErrorMessage)
			}
			if reqs := llm.Requests()[reqStart:]; len(reqs) != 1 || wireSystemPrompt(t, reqs[0].Body) != l1AfterRebind {
				t.Errorf("pad turn %d reqs=%d mutated Layer 1 before /compact", i+1, len(reqs))
			}
		}
		_ = runManualCompact(t, srv, llm, sessA1, "2e-refresh", "## Summary\nCompacted before Layer 1 refresh.", 3000)
		l1AfterCompact := runTurnLayer1(t, srv, llm, sessA1, "verify /compact refreshes Layer 1", "Refreshed.")
		if l1AfterCompact == l1AfterRebind {
			t.Errorf("/compact failed to refresh sessA1 Layer 1")
		}
		assertContainsAll(t, "post-compact Layer 1", l1AfterCompact, "PROJ_A_MEM_POST_COMPACT_CANARY_2E")

		glob25Body, glob25Kept, glob25Drop, glob25Next := makeOver25KiBMemory("GLOBAL_25K_HEAD_CANARY_2E", "glob25", "GLOBAL_25K_TAIL_TRUNCATED_CANARY_2E")
		mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "MEMORY.md", "content": glob25Body, "expected_version": rGlobal.Version})
		mustPutMemory(t, srv, jsonObj{"scope": "project", "project_id": projB, "path": "MEMORY.md", "content": makeOver200LinesMemory("PROJ_B_200L_HEAD_CANARY_2E", "projb-line", "PROJ_B_200L_TAIL_TRUNCATED_CANARY_2E"), "expected_version": rProjB.Version})
		l1Cross := runTurnLayer1(t, srv, llm, newProjSess(projB), "verify cross-scope dual truncation caps", "Cross caps ok.")
		assertContainsAll(t, "cross-cap Layer 1", l1Cross, "GLOBAL_25K_HEAD_CANARY_2E", glob25Kept, "PROJ_B_200L_HEAD_CANARY_2E", "projb-line-200")
		assertOmitsAll(t, "cross-cap Layer 1", l1Cross, glob25Drop, "GLOBAL_25K_TAIL_TRUNCATED_CANARY_2E", "projb-line-201", "PROJ_B_200L_TAIL_TRUNCATED_CANARY_2E", "PROJ_B_NOTES_V1_CANARY", "PROJ_A_NOTES_V1_CANARY")
		assertScopedTruncationHint(t, "cross global >25KiB", l1Cross, "GLOBAL_25K_HEAD_CANARY_2E", "PROJ_B_200L_HEAD_CANARY_2E", glob25Kept, glob25Next)
		assertScopedTruncationHint(t, "cross project >200 lines", l1Cross, "PROJ_B_200L_HEAD_CANARY_2E", "GLOBAL_25K_HEAD_CANARY_2E", "projb-line-200", 201)

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("secret_hard_block_http_and_tools_without_false_positive", func(t *testing.T) {
		// Non-prefix literal key verifies Layer 2 auth.json exact matching independent of static regexes.
		const literalProviderKey = "eri-provider-literal-token-9f8e7d6c5b4a3210"
		const safeEnvDoc = "# Env Notes\nExport OPENAI_API_KEY=${OPENAI_API_KEY} and GITHUB_TOKEN in your shell.\n"
		ghpSecret := "ghp_" + "1234567890abcdef1234567890abcdef1234"
		pemSecret := "-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQCtest\n-----END " + "PRIVATE KEY-----\n"

		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{APIKey: literalProviderKey})
		globalDir := filepath.Join(home.HomeDir, "memory", "global")
		if res := mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "env-guide.md", "content": safeEnvDoc}); !res.Created || res.Version != sha256Version(safeEnvDoc) {
			t.Errorf("safe env guide PUT unexpected response: %+v", res)
		}
		assertFileEquals(t, filepath.Join(globalDir, "env-guide.md"), safeEnvDoc)
		snapAfterSafe := snapshotDirBodies(t, globalDir)

		for _, tc := range []struct {
			name, path, probe string
			body              jsonObj
		}{
			{"http_ghp_token", "bad-ghp.md", ghpSecret, jsonObj{"scope": "global", "path": "bad-ghp.md", "content": "token: " + ghpSecret + "\n"}},
			{"http_pem_key", "bad-pem.md", "MIIEvQIBADANBgkqhkiG9w0", jsonObj{"scope": "global", "path": "bad-pem.md", "content": pemSecret}},
			{"http_auth_literal", "bad-auth.md", literalProviderKey, jsonObj{"scope": "global", "path": "bad-auth.md", "content": "key=" + literalProviderKey + "\n"}},
			// Secret check must run before optimistic-lock conflict draft saving so secrets never land in .conflict files.
			{"http_conflict_draft_bypass", "", ghpSecret, jsonObj{
				"scope": "global", "path": "env-guide.md", "content": "token: " + ghpSecret + "\n",
				"expected_version": "sha256:0000000000000000000000000000000000000000000000000000000000000000", "save_conflict_draft": true,
			}},
		} {
			var errEnv apiErrorEnvelope
			st, raw := srv.DoJSON(t, http.MethodPut, "/api/memory/file", tc.body, &errEnv)
			if rule, _ := errEnv.Error.Details["rule"].(string); st != http.StatusUnprocessableEntity || errEnv.Error.Code != "secret_detected" || strings.TrimSpace(rule) == "" {
				t.Errorf("%s: status=%d code=%q body=%s, want 422 secret_detected with details.rule", tc.name, st, errEnv.Error.Code, string(raw))
			}
			if bytes.Contains(raw, []byte(tc.probe)) {
				t.Errorf("%s: 422 response leaked plaintext secret", tc.name)
			}
			if tc.path != "" {
				assertNotExists(t, tc.name, filepath.Join(globalDir, tc.path))
			}
		}
		if !maps.Equal(snapshotDirBodies(t, globalDir), snapAfterSafe) {
			t.Errorf("rejected HTTP secret PUTs mutated %s", globalDir)
		}

		mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "tool-target.md", "content": "SAFE_TOOL_BASELINE_2E\n"})
		sessID := srv.CreateSession(t, home.ModelRef)
		_, actsSec := runToolTurn(t, srv, llm, sessID, "attempt secret memory writes and edits", 1200, []harness.MockToolCall{
			mkCall("call_sec_w_ghp", "write", jsonObj{"path": "memory://global/tool-ghp.md", "content": "gh=" + ghpSecret}),
			mkCall("call_sec_w_pem", "write", jsonObj{"path": "memory://global/tool-pem.md", "content": pemSecret}),
			mkCall("call_sec_w_auth", "write", jsonObj{"path": "memory://global/tool-auth.md", "content": "key=" + literalProviderKey}),
			mkCall("call_sec_e_ghp", "edit", jsonObj{"path": "memory://global/env-guide.md", "old_text": "# Env Notes", "new_text": "gh=" + ghpSecret}),
			mkCall("call_sec_e_auth", "edit", jsonObj{"path": "memory://global/tool-target.md", "old_text": "SAFE_TOOL_BASELINE_2E", "new_text": "key=" + literalProviderKey}),
		}, "Blocked by secret detection.", "Confirmed secret writes rejected.")
		for i, probe := range []string{ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey, ghpSecret, literalProviderKey} {
			act := actsSec[i]
			if !act.ResultIsError || act.ResultMetadata["error_code"] != "secret_detected" || strings.Contains(act.ResultContent+act.ErrorMessage+act.ResultSummary, probe) {
				t.Errorf("secret tool call[%d] must fail with secret_detected and zero plaintext echo: %+v", i, act)
			}
			for k, v := range act.ResultMetadata {
				if strings.Contains(v, probe) {
					t.Errorf("secret tool call[%d] ResultMetadata[%q] leaked plaintext secret", i, k)
				}
			}
		}
		for _, blocked := range []string{"tool-ghp.md", "tool-pem.md", "tool-auth.md"} {
			assertNotExists(t, blocked, filepath.Join(globalDir, blocked))
		}
		assertFileEquals(t, filepath.Join(globalDir, "env-guide.md"), safeEnvDoc)
		assertFileEquals(t, filepath.Join(globalDir, "tool-target.md"), "SAFE_TOOL_BASELINE_2E\n")

		_, actsSafe := runToolTurn(t, srv, llm, sessID, "save safe env guide via write and edit", 1200, []harness.MockToolCall{
			mkCall("call_safe_write", "write", jsonObj{"path": "memory://global/tool-safe.md", "content": safeEnvDoc}),
			mkCall("call_safe_edit", "edit", jsonObj{"path": "memory://global/tool-target.md", "old_text": "SAFE_TOOL_BASELINE_2E", "new_text": strings.TrimSuffix(safeEnvDoc, "\n")}),
		}, "Saved safe env guide.")
		if actsSafe[0].ResultIsError || actsSafe[1].ResultIsError {
			t.Fatalf("safe tool write/edit failed: %+v", actsSafe)
		}
		assertFileEquals(t, filepath.Join(globalDir, "tool-safe.md"), safeEnvDoc)
		assertFileEquals(t, filepath.Join(globalDir, "tool-target.md"), safeEnvDoc)

		llm.AssertDrained(t)
		srv.Stop()
		assertSecretHardening(t, home.HomeDir, srv.Logs(), ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey)
	})

	t.Run("version_lock_conflict_draft_and_true_delete_forgetting", func(t *testing.T) {
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{})
		globalDir := filepath.Join(home.HomeDir, "memory", "global")
		const v1Body, v2Body, draftBody = "V1_PREFS_CONTENT\n", "V2_PREFS_CONTENT\n", "HUMAN_CONFLICT_DRAFT_CONTENT\n"

		r1 := mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "prefs.md", "content": v1Body, "create_only": true})
		if !r1.Created || r1.Version != sha256Version(v1Body) {
			t.Fatalf("create prefs.md got=%+v want created=true version=%s", r1, sha256Version(v1Body))
		}
		snapV1 := snapshotDirBodies(t, globalDir)
		assertPutConflict(t, srv, jsonObj{"scope": "global", "path": "prefs.md", "content": "MISSING_VER\n"}, r1.Version, v1Body)
		if !maps.Equal(snapshotDirBodies(t, globalDir), snapV1) {
			t.Errorf("409 missing-version PUT mutated %s", globalDir)
		}

		r2 := mustPutMemory(t, srv, jsonObj{"scope": "global", "path": "prefs.md", "content": v2Body, "expected_version": r1.Version})
		if r2.Created || r2.Version != sha256Version(v2Body) {
			t.Fatalf("update prefs.md got=%+v want created=false version=%s", r2, sha256Version(v2Body))
		}
		if !slices.ContainsFunc(listMemory(t, srv, "scope=global"), func(it memoryItemDTO) bool { return it.Path == "prefs.md" && it.Version == r2.Version }) {
			t.Errorf("GET /api/memory?scope=global missing prefs.md version=%s", r2.Version)
		}
		snapV2 := snapshotDirBodies(t, globalDir)
		assertPutConflict(t, srv, jsonObj{"scope": "global", "path": "prefs.md", "content": "STALE_NO_DRAFT\n", "expected_version": r1.Version}, r2.Version, v2Body)
		if !maps.Equal(snapshotDirBodies(t, globalDir), snapV2) {
			t.Errorf("stale PUT without save_conflict_draft mutated %s", globalDir)
		}

		staleDetails := assertPutConflict(t, srv, jsonObj{"scope": "global", "path": "prefs.md", "content": draftBody, "expected_version": r1.Version, "save_conflict_draft": true}, r2.Version, v2Body)
		draftRel, _ := staleDetails["conflict_draft_path"].(string)
		if !strings.HasPrefix(draftRel, "prefs.conflict-") || !strings.HasSuffix(draftRel, ".md") {
			t.Errorf("invalid conflict_draft_path=%q, want prefs.conflict-<short_id>.md", draftRel)
		} else {
			assertFileEquals(t, filepath.Join(globalDir, filepath.FromSlash(draftRel)), draftBody)
		}
		snapBeforeTools := snapshotDirBodies(t, globalDir)
		if len(snapBeforeTools) != 2 {
			t.Errorf("expected prefs.md + 1 human conflict draft, got %v", slices.Collect(maps.Keys(snapBeforeTools)))
		}

		_, confActs := runToolTurn(t, srv, llm, srv.CreateSession(t, home.ModelRef), "attempt conflicting writes and edit on prefs.md", 1200, []harness.MockToolCall{
			mkCall("call_conf_missing", "write", jsonObj{"path": "memory://global/prefs.md", "content": "MODEL_NO_VER\n"}),
			mkCall("call_conf_stale", "write", jsonObj{"path": "memory://global/prefs.md", "content": "MODEL_STALE_VER\n", "expected_version": r1.Version}),
			mkCall("call_conf_edit_stale", "edit", jsonObj{"path": "memory://global/prefs.md", "old_text": "V2_PREFS_CONTENT", "new_text": "MODEL_STALE_EDIT", "expected_version": r1.Version}),
		}, "Blocked by version conflict.", "Confirmed version conflict rejected.")
		for i, act := range confActs {
			if !act.ResultIsError || act.ResultMetadata["error_code"] != "version_conflict" || act.ResultMetadata["current_version"] != r2.Version {
				t.Errorf("tool conflict[%d] want error_code=version_conflict current_version=%q, got %+v", i, r2.Version, act)
			}
		}
		if !maps.Equal(snapshotDirBodies(t, globalDir), snapBeforeTools) {
			t.Errorf("tool conflict mutated files or drafts in %s", globalDir)
		}

		assertAPIError(t, srv, http.MethodDelete, "/api/memory/file?scope=global&path=prefs.md", nil, http.StatusBadRequest, "invalid_input")
		staleQ := url.Values{"scope": {"global"}, "path": {"prefs.md"}, "expected_version": {r1.Version}}.Encode()
		assertAPIError(t, srv, http.MethodDelete, "/api/memory/file?"+staleQ, nil, http.StatusConflict, "conflict")
		validQ := url.Values{"scope": {"global"}, "path": {"prefs.md"}, "expected_version": {r2.Version}}.Encode()
		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/memory/file?"+validQ, nil, nil); st != http.StatusNoContent {
			t.Fatalf("valid DELETE status=%d body=%s, want 204", st, string(raw))
		}
		assertNotExists(t, "deleted prefs.md", filepath.Join(globalDir, "prefs.md"))
		if draftRel != "" {
			assertFileEquals(t, filepath.Join(globalDir, filepath.FromSlash(draftRel)), draftBody)
		}
		if slices.ContainsFunc(listMemory(t, srv, "scope=global"), func(it memoryItemDTO) bool { return it.Path == "prefs.md" }) {
			t.Errorf("deleted prefs.md still appears in GET /api/memory?scope=global")
		}
		assertAPIError(t, srv, http.MethodGet, "/api/memory/file?scope=global&path=prefs.md", nil, http.StatusNotFound, "not_found")
		assertAPIError(t, srv, http.MethodDelete, "/api/memory/file?"+validQ, nil, http.StatusNotFound, "not_found")
		assertDirTreeClean(t, filepath.Join(home.HomeDir, "memory"), []string{"V2_PREFS_CONTENT"}, []string{"forgotten.md"})

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})
}

type (
	apiErrorEnvelope struct {
		Error struct {
			Code    string  `json:"code"`
			Message string  `json:"message"`
			Details jsonObj `json:"details"`
		} `json:"error"`
	}
	skillItemDTO struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      string `json:"source"`
		Path        string `json:"path"`
		Archived    bool   `json:"archived"`
	}
	skillsResponse struct {
		Items    []skillItemDTO `json:"items"`
		AgentsMD struct {
			Path   string `json:"path"`
			Loaded bool   `json:"loaded"`
		} `json:"agents_md"`
	}
	memoryItemDTO struct {
		Path    string `json:"path"`
		Version string `json:"version"`
	}
	memoryPutResponse struct {
		Created bool   `json:"created"`
		Version string `json:"version"`
	}
	fileSnap struct {
		Body    []byte
		ModTime time.Time
	}
)

func mkCall(id, name string, args jsonObj) harness.MockToolCall {
	return harness.MockToolCall{ID: id, Name: name, Args: args}
}

func startKnowledgeEnv(t *testing.T, cfg harness.HomeConfig) (*harness.MockLLM, *harness.Home, *harness.Server) {
	t.Helper()
	llm := harness.NewMockLLM(t)
	cfg.BaseURL = llm.URL
	home := harness.NewIsolatedHome(t, cfg)
	return llm, home, harness.StartServer(t, home)
}

func wireSystemPrompt(t *testing.T, body []byte) string {
	t.Helper()
	var req struct {
		Messages []wireChatMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode wire request: %v", err)
	}
	var parts []string
	for _, m := range req.Messages {
		if m.Role == "system" || m.Role == "developer" {
			parts = append(parts, wireMessageText(m.Content))
		}
	}
	l1 := strings.Join(parts, "\n")
	if strings.Contains(l1, "skill://") || bytes.Contains(req.Tools, []byte("skill://")) {
		t.Errorf("wire request Layer 1 or tools schema still contains legacy skill://")
	}
	return l1
}

func runTurnLayer1(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID, userText, reply string) string {
	t.Helper()
	reqStart := len(llm.Requests())
	llm.Enqueue(harness.ScriptStep{Text: reply, PromptTokens: 1200})
	if run, _ := srv.SendAndWaitRun(t, sessID, userText, 20*time.Second); run.Status != "completed" {
		t.Fatalf("turn %q status=%s err=%s", userText, run.Status, run.ErrorMessage)
	}
	reqs := llm.Requests()[reqStart:]
	if len(reqs) != 1 {
		t.Fatalf("turn %q captured %d wire requests, want 1", userText, len(reqs))
	}
	return wireSystemPrompt(t, reqs[0].Body)
}

func runToolTurn(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID, userText string, promptTokens int, calls []harness.MockToolCall, closings ...string) (string, []harness.ActionDTO) {
	t.Helper()
	reqStart := len(llm.Requests())
	steps := make([]harness.ScriptStep, 1, 1+len(closings))
	steps[0] = harness.ScriptStep{ToolCalls: calls, PromptTokens: promptTokens}
	for i, c := range closings {
		steps = append(steps, harness.ScriptStep{Text: c, PromptTokens: promptTokens + 200*(i+1)})
	}
	llm.Enqueue(steps...)
	run, acts := srv.SendAndWaitRun(t, sessID, userText, 20*time.Second)
	if run.Status != "completed" || len(acts) != len(calls) {
		t.Fatalf("tool turn %q failed: run=%+v actions=%d want=%d", userText, run, len(acts), len(calls))
	}
	reqs := llm.Requests()[reqStart:]
	if len(reqs) != len(steps) {
		t.Fatalf("tool turn %q captured %d wire requests, want %d", userText, len(reqs), len(steps))
	}
	l1First := wireSystemPrompt(t, reqs[0].Body)
	for i := 1; i < len(reqs); i++ {
		if wireSystemPrompt(t, reqs[i].Body) != l1First {
			t.Errorf("tool turn %q step %d mutated Layer 1 within the same run", userText, i+1)
		}
	}
	return l1First, acts
}

func assertMemoryReadOK(t *testing.T, label string, act harness.ActionDTO, wantBody, forbid string) {
	t.Helper()
	if wantVer := sha256Version(wantBody); act.ResultIsError || !strings.Contains(act.ResultContent, strings.TrimSpace(wantBody)) || act.ResultMetadata["version"] != wantVer {
		t.Errorf("%s failed: want content=%q version=%q, got %+v", label, strings.TrimSpace(wantBody), wantVer, act)
	}
	if forbid != "" && strings.Contains(act.ResultContent, forbid) {
		t.Errorf("%s leaked forbidden token %q", label, forbid)
	}
}

func sha256Version(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func makeOver200LinesMemory(head, prefix, tail string) string {
	var b strings.Builder
	b.WriteString("# Memory\n" + head + "\n")
	for i := 3; i <= 224; i++ {
		fmt.Fprintf(&b, "%s-%03d\n", prefix, i)
	}
	return b.String() + tail + "\n"
}

func makeOver25KiBMemory(head, prefix, tail string) (body, kept, dropped string, nextLine int) {
	var b strings.Builder
	b.WriteString("# Memory\n" + head + "\n")
	// 400B lines make the last kept line land at ~25,235B (>25,000B decimal, <=25KiB even with hint reserve) and the next at ~25,635B (>25KiB).
	used, keptLine := b.Len(), 2
	for lineNo := 3; lineNo <= 102; lineNo++ {
		tag := fmt.Sprintf("%s-L%03d-", prefix, lineNo)
		line := tag + strings.Repeat("x", 400-len(tag)-1) + "\n"
		b.WriteString(line)
		if used+len(line) <= 25*1024 {
			used, keptLine = used+len(line), lineNo
		}
	}
	return b.String() + tail + "\n", fmt.Sprintf("%s-L%03d-", prefix, keptLine), fmt.Sprintf("%s-L%03d-", prefix, keptLine+1), keptLine + 1
}

func mustCreateID(t *testing.T, srv *harness.Server, path string, body jsonObj) string {
	t.Helper()
	var resp struct {
		ID string `json:"id"`
	}
	if st, raw := srv.DoJSON(t, http.MethodPost, path, body, &resp); st != http.StatusCreated || resp.ID == "" {
		t.Fatalf("POST %s status=%d body=%s", path, st, string(raw))
	}
	return resp.ID
}

func mustPutMemory(t *testing.T, srv *harness.Server, body jsonObj) memoryPutResponse {
	t.Helper()
	var resp memoryPutResponse
	if st, raw := srv.DoJSON(t, http.MethodPut, "/api/memory/file", body, &resp); st != http.StatusOK {
		t.Fatalf("PUT /api/memory/file status=%d body=%s, want 200", st, string(raw))
	}
	return resp
}

func listMemory(t *testing.T, srv *harness.Server, rawQuery string) []memoryItemDTO {
	t.Helper()
	var resp struct {
		Items []memoryItemDTO `json:"items"`
	}
	if st, raw := srv.DoJSON(t, http.MethodGet, "/api/memory?"+rawQuery, nil, &resp); st != http.StatusOK || resp.Items == nil {
		t.Fatalf("GET /api/memory?%s status=%d body=%s, want 200 with non-null items", rawQuery, st, string(raw))
	}
	return resp.Items
}

func assertAPIError(t *testing.T, srv *harness.Server, method, path string, body any, wantStatus int, wantCode string) {
	t.Helper()
	var errEnv apiErrorEnvelope
	if st, raw := srv.DoJSON(t, method, path, body, &errEnv); st != wantStatus || errEnv.Error.Code != wantCode {
		t.Errorf("%s %s status=%d code=%q body=%s, want %d %s", method, path, st, errEnv.Error.Code, string(raw), wantStatus, wantCode)
	}
}

func assertPutConflict(t *testing.T, srv *harness.Server, body jsonObj, wantVer, wantContent string) jsonObj {
	t.Helper()
	var errEnv apiErrorEnvelope
	if st, raw := srv.DoJSON(t, http.MethodPut, "/api/memory/file", body, &errEnv); st != http.StatusConflict || errEnv.Error.Code != "conflict" || errEnv.Error.Details["current_version"] != wantVer || errEnv.Error.Details["current_content"] != wantContent {
		t.Errorf("PUT /api/memory/file status=%d body=%s, want 409 conflict with current_version=%q", st, string(raw), wantVer)
	}
	return errEnv.Error.Details
}

func getSkills(t *testing.T, srv *harness.Server, rawQuery string) skillsResponse {
	t.Helper()
	path := "/api/skills"
	if rawQuery != "" {
		path += "?" + rawQuery
	}
	var resp skillsResponse
	if st, raw := srv.DoJSON(t, http.MethodGet, path, nil, &resp); st != http.StatusOK || resp.Items == nil {
		t.Fatalf("GET %s status=%d body=%s, want 200 with non-null items", path, st, string(raw))
	}
	for _, it := range resp.Items {
		if strings.Contains(it.Path, "skill://") {
			t.Errorf("GET %s: skill %q returned forbidden skill:// path %q", path, it.Name, it.Path)
		}
	}
	return resp
}

func writeRelFile(t *testing.T, base, rel, body string) string {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func writeSkillFile(t *testing.T, skillsRoot, name, desc string, archived bool) string {
	t.Helper()
	arch := ""
	if archived {
		arch = "archived: true\n"
	}
	return writeRelFile(t, skillsRoot, name+"/SKILL.md", fmt.Sprintf("---\nname: %s\ndescription: %s\n%s---\n\n# %s\n", name, desc, arch, name))
}

func assertFileEquals(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("file %s mismatch: err=%v got=%q want=%q", path, err, string(got), want)
	}
}

func assertNotExists(t *testing.T, label, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s unexpectedly exists at %s (err=%v)", label, path, err)
	}
}

func assertPathUnder(t *testing.T, root, target string) {
	t.Helper()
	if rel, err := filepath.Rel(cleanEvalPath(root), cleanEvalPath(target)); err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("path %q escaped expected root %q (rel=%q err=%v)", target, root, rel, err)
	}
}

func hasSkill(items []skillItemDTO, name string) bool {
	return slices.ContainsFunc(items, func(it skillItemDTO) bool { return it.Name == name })
}

func assertSingleSkill(t *testing.T, label string, items []skillItemDTO, name, wantSrc, wantDesc, wantPath string, wantArchived bool) {
	t.Helper()
	var matched []skillItemDTO
	for _, it := range items {
		if it.Name == name {
			matched = append(matched, it)
		}
	}
	if len(matched) != 1 || matched[0].Source != wantSrc || matched[0].Description != wantDesc || matched[0].Archived != wantArchived || !sameCleanPath(matched[0].Path, wantPath) {
		t.Errorf("%s: skill %q matched=%+v, want single {source:%q desc:%q path:%q archived:%v}", label, name, matched, wantSrc, wantDesc, wantPath, wantArchived)
	}
}

func cleanEvalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isPathByte(b byte) bool {
	return isWordByte(b) || b == '.' || b == '_' || b == '/' || b == '\\' || b == '-'
}

func countBounded(text, needle string, isPart func(byte) bool) int {
	count, off := 0, 0
	for needle != "" {
		i := strings.Index(text[off:], needle)
		if i < 0 {
			return count
		}
		if pos, end := off+i, off+i+len(needle); (pos == 0 || !isPart(text[pos-1])) && (end == len(text) || !isPart(text[end])) {
			count++
		}
		off += i + 1
	}
	return 0
}

func hasAnySubstr(s string, subs ...string) bool {
	return slices.ContainsFunc(subs, func(sub string) bool { return strings.Contains(s, sub) })
}

func assertSkillL0Entry(t *testing.T, label, text, name, wantSrc, wantDesc, expectedPath string) {
	t.Helper()
	if n := strings.Count(text, wantDesc); n != 1 {
		t.Errorf("%s: skill %q description appeared %d times, want 1", label, name, n)
	}
	resolved, seen, totalPaths, matchedCand := cleanEvalPath(expectedPath), map[string]bool{}, 0, ""
	for _, cand := range []string{resolved, filepath.ToSlash(resolved), expectedPath, filepath.ToSlash(expectedPath)} {
		if cand == "" || seen[cand] {
			continue
		}
		seen[cand] = true
		if c := countBounded(text, cand, isPathByte); c > 0 {
			totalPaths, matchedCand = totalPaths+c, cand
		}
	}
	if totalPaths != 1 {
		t.Errorf("%s: skill %q exact real path %q appeared %d times, want 1", label, name, expectedPath, totalPaths)
		return
	}
	lines, entry := strings.Split(text, "\n"), ""
	for i, ln := range lines {
		if strings.Contains(ln, wantDesc) {
			if entry = ln; !strings.Contains(entry, matchedCand) {
				entry = strings.Join(lines[max(0, i-1):min(len(lines), i+2)], "\n")
			}
			break
		}
	}
	if !strings.Contains(entry, name) || !strings.Contains(entry, matchedCand) {
		t.Errorf("%s: skill %q L0 entry missing name or path alongside description: %q", label, name, entry)
		return
	}
	meta := strings.ToLower(strings.NewReplacer(matchedCand, "", wantDesc, "", name, "").Replace(entry))
	if countBounded(meta, wantSrc, isWordByte) == 0 {
		t.Errorf("%s: skill %q L0 entry missing source tag %q in %q", label, name, wantSrc, entry)
	}
	for _, other := range []string{"workspace", "personal", "builtin"} {
		if other != wantSrc && countBounded(meta, other, isWordByte) > 0 {
			t.Errorf("%s: skill %q L0 entry carried wrong source tag %q (want %q) in %q", label, name, other, wantSrc, entry)
		}
	}
}

func assertScopedTruncationHint(t *testing.T, label, text, startAnchor, stopAnchor, lastKeptCanary string, nextLine int) {
	t.Helper()
	idx := strings.Index(text, startAnchor)
	if idx < 0 {
		t.Errorf("%s missing start anchor %q", label, startAnchor)
		return
	}
	section := text[idx:]
	if stopAnchor != "" {
		if end := strings.Index(section, stopAnchor); end >= 0 {
			section = section[:end]
		}
	}
	keptIdx := strings.Index(section, lastKeptCanary)
	if keptIdx < 0 {
		t.Errorf("%s missing last kept canary %q", label, lastKeptCanary)
		return
	}
	tail := section[keptIdx+len(lastKeptCanary):]
	if !hasAnySubstr(strings.ToLower(tail), "read", "offset", "continue", "续读", "继续") || countBounded(tail, strconv.Itoa(nextLine), isWordByte) == 0 {
		t.Errorf("%s missing continuation hint targeting next line %d after %q", label, nextLine, lastKeptCanary)
	}
}

func snapshotDirFiles(t *testing.T, dir string) map[string]fileSnap {
	t.Helper()
	out := map[string]fileSnap{}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return out
	}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[filepath.ToSlash(rel)] = fileSnap{Body: raw, ModTime: info.ModTime()}
		return nil
	}); err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return out
}

func snapshotDirBodies(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for k, v := range snapshotDirFiles(t, dir) {
		out[k] = string(v.Body)
	}
	return out
}

func assertDirTreeClean(t *testing.T, dir string, forbiddenTokens, forbiddenNames []string) {
	t.Helper()
	for rel, snap := range snapshotDirFiles(t, dir) {
		for _, fn := range forbiddenNames {
			if strings.EqualFold(filepath.Base(rel), fn) {
				t.Errorf("forbidden file %s found under %s", rel, dir)
			}
		}
		for _, tok := range forbiddenTokens {
			if tok != "" && bytes.Contains(snap.Body, []byte(tok)) {
				t.Errorf("forbidden token %q found in %s", tok, rel)
			}
		}
	}
}

func assertSecretHardening(t *testing.T, homeDir, logs string, probes ...string) {
	t.Helper()
	if info, err := os.Stat(filepath.Join(homeDir, "auth.json")); err != nil {
		t.Errorf("auth.json missing: %v", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("auth.json permissions = %04o, want 0600", info.Mode().Perm())
	}
	assertOmitsAll(t, "server logs", logs, probes...)
	assertDirTreeClean(t, filepath.Join(homeDir, "memory"), probes, nil)
	assertDirTreeClean(t, filepath.Join(homeDir, "blobs"), probes, nil)
	db := harness.OpenStateDBReadOnly(t, homeDir)
	for _, tbl := range listUserTables(t, db) {
		// Messages(assistant) and actions.args_json legitimately store model tool_use inputs; scan all other tables and result columns.
		if tbl != "messages" && tbl != "actions" {
			scanTelemetryTableForForbidden(t, db, tbl, probes)
		}
	}
	scanQueryForForbidden(t, db, "actions result columns", `SELECT COALESCE(result_content,''), COALESCE(result_summary,''), COALESCE(error_message,''), COALESCE(result_metadata_json,'') FROM actions`, probes)
	scanQueryForForbidden(t, db, "tool_result messages", `SELECT content_json, metadata_json FROM messages WHERE role = 'tool_result'`, probes)
}

func listUserTables(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	return tables
}

func scanQueryForForbidden(t *testing.T, db *sql.DB, label, query string, probes []string) {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Errorf("query %s: %v", label, err)
		return
	}
	defer func() { _ = rows.Close() }()
	cols, _ := rows.Columns()
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			t.Errorf("scan %s: %v", label, err)
			return
		}
		for _, v := range vals {
			switch x := v.(type) {
			case string:
				assertOmitsAll(t, label, x, probes...)
			case []byte:
				assertOmitsAll(t, label, string(x), probes...)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Errorf("iterate %s: %v", label, err)
	}
}
