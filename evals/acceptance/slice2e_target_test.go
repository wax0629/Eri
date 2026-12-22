//go:build eval

package acceptance_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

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
		// Plant sentinel files in the eri serve subprocess CWD to catch accidental relative-path fallback.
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
		writeRelFile(t, scratchWS.RootPath, "AGENTS.md", "SCRATCH_AGENTS_FORBIDDEN_CANARY\n")
		writeSkillFile(t, filepath.Join(scratchWS.RootPath, ".agents", "skills"), "scratch-skill", "SCRATCH_SKILL_FORBIDDEN_DESC", false)
		if sk := getSkills(t, srv, "session_id="+sessScratch); sk.AgentsMD.Loaded || hasSkill(sk.Items, "scratch-skill") || hasSkill(sk.Items, "cwd-skill") {
			t.Errorf("unbound scratch session must not load AGENTS.md or skills: %+v", sk)
		}
		l1Scratch := runTurnLayer1(t, srv, llm, sessScratch, "check scratch isolation", "Scratch ok.")
		assertOmitsAll(t, "scratch Layer 1", l1Scratch, "SCRATCH_AGENTS_FORBIDDEN_CANARY", "scratch-skill", "SCRATCH_SKILL_FORBIDDEN_DESC", "CWD_FORBIDDEN_CANARY", "cwd-skill")

		dirNoAgents := t.TempDir()
		writeRelFile(t, dirNoAgents, "CLAUDE.md", "CLAUDE_FALLBACK_FORBIDDEN_CANARY\n")
		writeRelFile(t, dirNoAgents, "GEMINI.md", "GEMINI_FALLBACK_FORBIDDEN_CANARY\n")
		writeRelFile(t, dirNoAgents, "nested/AGENTS.md", "SUBDIR_AGENTS_FORBIDDEN_CANARY\n")
		sessNoAgents := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessNoAgents, dirNoAgents)
		if sk := getSkills(t, srv, "session_id="+sessNoAgents); sk.AgentsMD.Loaded {
			t.Errorf("dir without root AGENTS.md must not load fallback/subdir rules: %+v", sk.AgentsMD)
		}
		l1NoAgents := runTurnLayer1(t, srv, llm, sessNoAgents, "check no AGENTS.md fallback", "No agents ok.")
		assertOmitsAll(t, "no-AGENTS Layer 1", l1NoAgents, "CLAUDE_FALLBACK_FORBIDDEN_CANARY", "GEMINI_FALLBACK_FORBIDDEN_CANARY", "SUBDIR_AGENTS_FORBIDDEN_CANARY", "CWD_FORBIDDEN_CANARY")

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
		assertContainsAll(t, "bound Layer 1", l1Bound, "BOUND_ROOT_AGENTS_CANARY_2E", "ws-only-skill", "WORKSPACE_ONLY_SKILL_DESC_2E")
		assertContainsRealPath(t, "bound Layer 1", l1Bound, wsSkillPath)
		assertOmitsAll(t, "bound Layer 1", l1Bound, "BOUND_CLAUDE_IGNORED_CANARY", "BOUND_SUBDIR_IGNORED_CANARY", "CWD_FORBIDDEN_CANARY", "skill://")

		_, skillActs := runToolTurn(t, srv, llm, sessBound, "read real skill file and reject legacy scheme", 1200, []harness.MockToolCall{
			{ID: "call_skill_real_read", Name: "read", Args: map[string]any{"path": wsSkillPath}},
			{ID: "call_skill_dead_uri", Name: "read", Args: map[string]any{"path": "skill://ws-only-skill/SKILL.md"}},
		}, "Loaded real skill and rejected legacy scheme.", "Confirmed legacy skill URI rejected.")
		if skillActs[0].ResultIsError || !strings.Contains(skillActs[0].ResultContent, "# ws-only-skill") {
			t.Errorf("read(real skill path) failed: %+v", skillActs[0])
		}
		if !skillActs[1].ResultIsError || skillActs[1].ResultMetadata["error_code"] != "invalid_arguments" {
			t.Errorf("read(skill://...) must fail with invalid_arguments: %+v", skillActs[1])
		}

		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/sessions/"+sessBound+"/workspace", nil, nil); st != http.StatusNoContent {
			t.Fatalf("DELETE session workspace status=%d body=%s, want 204", st, string(raw))
		}
		if sk := getSkills(t, srv, "session_id="+sessBound); sk.AgentsMD.Loaded || hasSkill(sk.Items, "ws-only-skill") {
			t.Errorf("unbound session still exposes previous AGENTS.md or project skill: %+v", sk)
		}
		l1AfterUnbind := runTurnLayer1(t, srv, llm, sessBound, "check after unbind", "Unbound ok.")
		assertOmitsAll(t, "post-unbind Layer 1", l1AfterUnbind, "BOUND_ROOT_AGENTS_CANARY_2E", "ws-only-skill", "WORKSPACE_ONLY_SKILL_DESC_2E", "CWD_FORBIDDEN_CANARY")

		// Invariant #3: missing dedicated workspace (Bound && !DirReady) must skip rules/skills and never fall back.
		projDir, dedicatedDir := t.TempDir(), t.TempDir()
		writeRelFile(t, projDir, "AGENTS.md", "PROJ_DEFAULT_WS_CANARY\n")
		writeSkillFile(t, filepath.Join(projDir, ".agents", "skills"), "proj-default-skill", "PROJ_DEFAULT_SKILL_DESC", false)
		writeRelFile(t, dedicatedDir, "AGENTS.md", "DEDICATED_WS_CANARY\n")
		writeSkillFile(t, filepath.Join(dedicatedDir, ".agents", "skills"), "dedicated-skill", "DEDICATED_SKILL_DESC", false)

		projMissing := mustCreateID(t, srv, "/api/projects", map[string]any{"name": "Missing Dedicated Dir Project"})
		if st, raw := srv.DoJSON(t, http.MethodPut, "/api/projects/"+projMissing+"/workspace", map[string]any{"root_path": projDir}, nil); st != http.StatusOK {
			t.Fatalf("PUT project workspace status=%d body=%s", st, string(raw))
		}
		sessMissing := mustCreateID(t, srv, "/api/sessions", map[string]any{"project_id": projMissing, "active_model": home.ModelRef})
		srv.BindSessionWorkspace(t, sessMissing, dedicatedDir)
		if err := os.RemoveAll(dedicatedDir); err != nil {
			t.Fatalf("remove dedicatedDir: %v", err)
		}
		if sk := getSkills(t, srv, "session_id="+sessMissing); sk.AgentsMD.Loaded || hasSkill(sk.Items, "dedicated-skill") || hasSkill(sk.Items, "proj-default-skill") || hasSkill(sk.Items, "cwd-skill") {
			t.Errorf("Bound&&!DirReady session fell back to project/cwd rules or skills: %+v", sk)
		}
		l1Missing := runTurnLayer1(t, srv, llm, sessMissing, "check missing dedicated dir zero fallback", "Skipped missing dir.")
		assertOmitsAll(t, "missing-dir Layer 1", l1Missing, "DEDICATED_WS_CANARY", "PROJ_DEFAULT_WS_CANARY", "CWD_FORBIDDEN_CANARY", "dedicated-skill", "proj-default-skill", "cwd-skill")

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

		initialSkills := getSkills(t, srv, "")
		var overlapName, builtinDesc string
		for _, item := range initialSkills.Items {
			if item.Source == "builtin" && !item.Archived {
				overlapName, builtinDesc = item.Name, item.Description
				if !strings.HasPrefix(cleanEvalPath(item.Path), cleanEvalPath(builtinDir)+string(filepath.Separator)) {
					t.Errorf("builtin skill %q path=%q outside %q", item.Name, item.Path, builtinDir)
				}
				break
			}
		}
		if overlapName == "" {
			overlapName, builtinDesc = "overlap-skill", "BUILTIN_OVERLAP_DESC_2E"
			bPath := writeSkillFile(t, builtinDir, overlapName, builtinDesc, false)
			assertSingleSkill(t, "builtin skills", getSkills(t, srv, "").Items, overlapName, "builtin", builtinDesc, bPath, false)
		}

		personalPath := writeSkillFile(t, filepath.Join(home.HomeDir, "skills"), overlapName, "PERSONAL_OVERLAP_DESC_2E", false)
		archivedPath := writeSkillFile(t, filepath.Join(home.HomeDir, "skills"), "archived-skill", "ARCHIVED_SKILL_DESC_2E", true)
		personalSkills := getSkills(t, srv, "")
		assertSingleSkill(t, "personal override", personalSkills.Items, overlapName, "personal", "PERSONAL_OVERLAP_DESC_2E", personalPath, false)
		assertSingleSkill(t, "archived personal", personalSkills.Items, "archived-skill", "personal", "ARCHIVED_SKILL_DESC_2E", archivedPath, true)

		sessPersonal := srv.CreateSession(t, home.ModelRef)
		l1Personal := runTurnLayer1(t, srv, llm, sessPersonal, "inspect personal skill L0", "Personal ok.")
		assertContainsAll(t, "personal Layer 1", l1Personal, overlapName, "PERSONAL_OVERLAP_DESC_2E")
		assertContainsRealPath(t, "personal Layer 1", l1Personal, personalPath)
		assertOmitsAll(t, "personal Layer 1", l1Personal, "archived-skill", "ARCHIVED_SKILL_DESC_2E", "skill://")
		if builtinDesc != "" && builtinDesc != "PERSONAL_OVERLAP_DESC_2E" {
			assertOmitsAll(t, "personal Layer 1 builtin desc", l1Personal, builtinDesc)
		}

		wsDir := t.TempDir()
		wsPath := writeSkillFile(t, filepath.Join(wsDir, ".agents", "skills"), overlapName, "WORKSPACE_OVERLAP_DESC_2E", false)
		sessWS := srv.CreateSession(t, home.ModelRef)
		srv.BindSessionWorkspace(t, sessWS, wsDir)
		assertSingleSkill(t, "workspace override", getSkills(t, srv, "session_id="+sessWS).Items, overlapName, "workspace", "WORKSPACE_OVERLAP_DESC_2E", wsPath, false)

		l1WS := runTurnLayer1(t, srv, llm, sessWS, "inspect workspace skill L0", "Workspace ok.")
		assertContainsAll(t, "workspace Layer 1", l1WS, overlapName, "WORKSPACE_OVERLAP_DESC_2E")
		assertContainsRealPath(t, "workspace Layer 1", l1WS, wsPath)
		assertOmitsAll(t, "workspace Layer 1", l1WS, "PERSONAL_OVERLAP_DESC_2E", "archived-skill", "ARCHIVED_SKILL_DESC_2E", "skill://")

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("layered_memory_project_isolation_truncation_and_layer1_session_lock", func(t *testing.T) {
		// W=32000, MaxOutput=4096 => T1=T2=23904, Tier2 tail=4780; avoids accidental auto-compact while enabling /compact.
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{ContextWindow: 32000, MaxOutput: 4096})

		projA := mustCreateID(t, srv, "/api/projects", map[string]any{"name": "Knowledge Project A"})
		projB := mustCreateID(t, srv, "/api/projects", map[string]any{"name": "Knowledge Project B"})
		assertAPIError(t, srv, http.MethodGet, "/api/memory?scope=project&project_id=prj_000000000000000000000000", nil, http.StatusNotFound, "not_found")
		assertAPIError(t, srv, http.MethodGet, "/api/memory/file?scope=global&path=notes.txt", nil, http.StatusBadRequest, "invalid_input")
		assertAPIError(t, srv, http.MethodGet, "/api/memory/file?scope=global&path=../escape.md", nil, http.StatusBadRequest, "invalid_input")

		var globalLines, projBLarge strings.Builder
		globalLines.WriteString("# Global Memory\nGLOBAL_MEM_HEAD_CANARY_2E\n")
		for i := 3; i <= 224; i++ {
			fmt.Fprintf(&globalLines, "global-line-%03d\n", i)
		}
		globalLines.WriteString("GLOBAL_MEM_TAIL_TRUNCATED_CANARY_2E\n")
		mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "MEMORY.md", "content": globalLines.String()})
		mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "topic.md", "content": "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY\n"})
		mustPutMemory(t, srv, map[string]any{"scope": "project", "project_id": projA, "path": "MEMORY.md", "content": "PROJ_A_MEM_INITIAL_CANARY_2E\n"})

		projBLarge.WriteString("# Project B Memory\nPROJ_B_MEM_HEAD_CANARY_2E\n")
		for i := 0; i < 100; i++ {
			fmt.Fprintf(&projBLarge, "projb-%03d-%s\n", i, strings.Repeat("b", 290))
		}
		projBLarge.WriteString("PROJ_B_MEM_25K_TAIL_TRUNCATED_CANARY_2E\n")
		mustPutMemory(t, srv, map[string]any{"scope": "project", "project_id": projB, "path": "MEMORY.md", "content": projBLarge.String()})

		sessA1 := mustCreateID(t, srv, "/api/sessions", map[string]any{"project_id": projA, "active_model": home.ModelRef})
		sessB1 := mustCreateID(t, srv, "/api/sessions", map[string]any{"project_id": projB, "active_model": home.ModelRef})

		l1A1Turn1, actsA1 := runToolTurn(t, srv, llm, sessA1, "write project notes and edit project MEMORY.md", 1500, []harness.MockToolCall{
			{ID: "call_mem_write_a", Name: "write", Args: map[string]any{"path": "memory://project/notes.md", "content": "PROJ_A_NOTES_V1_CANARY\n"}},
			{ID: "call_mem_edit_a", Name: "edit", Args: map[string]any{
				"path": "memory://project/MEMORY.md", "old_text": "PROJ_A_MEM_INITIAL_CANARY_2E",
				"new_text": "PROJ_A_MEM_INITIAL_CANARY_2E\nPROJ_A_MEM_UPDATED_BY_TOOL_CANARY",
			}},
		}, "Updated project A memory.")
		if actsA1[0].ResultIsError || actsA1[1].ResultIsError {
			t.Fatalf("sessA1 memory tool run failed: actions=%+v", actsA1)
		}
		assertContainsAll(t, "sessA1 turn1 Layer 1", l1A1Turn1, "GLOBAL_MEM_HEAD_CANARY_2E", "global-line-200", "PROJ_A_MEM_INITIAL_CANARY_2E")
		assertOmitsAll(t, "sessA1 turn1 Layer 1", l1A1Turn1, "global-line-201", "GLOBAL_MEM_TAIL_TRUNCATED_CANARY_2E", "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY", "PROJ_B_MEM_HEAD_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")
		assertScopedTruncationHint(t, "sessA1 >200-line global MEMORY.md", l1A1Turn1, "GLOBAL_MEM_HEAD_CANARY_2E", "PROJ_A_MEM_INITIAL_CANARY_2E")

		// Same session must keep Layer 1 byte-identical after tool writes so Prompt Cache stays intact.
		l1A1Turn2 := runTurnLayer1(t, srv, llm, sessA1, "confirm Layer 1 cache lock", "Still locked.")
		if l1A1Turn2 != l1A1Turn1 {
			t.Errorf("sessA1 Turn 2 Layer 1 mutated after tool memory write")
		}
		assertOmitsAll(t, "sessA1 turn2 Layer 1", l1A1Turn2, "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")

		sessA2 := mustCreateID(t, srv, "/api/sessions", map[string]any{"project_id": projA, "active_model": home.ModelRef})
		l1A2, readActs := runToolTurn(t, srv, llm, sessA2, "read project notes and global topic", 1400, []harness.MockToolCall{
			{ID: "call_read_proj_a", Name: "read", Args: map[string]any{"path": "memory://project/notes.md"}},
			{ID: "call_read_global_topic", Name: "read", Args: map[string]any{"path": "memory://global/topic.md"}},
		}, "Read project notes and global topic.")
		if readActs[0].ResultIsError || !strings.Contains(readActs[0].ResultContent, "PROJ_A_NOTES_V1_CANARY") || !strings.HasPrefix(readActs[0].ResultMetadata["version"], "sha256:") {
			t.Errorf("positive read(memory://project/notes.md) failed: %+v", readActs[0])
		}
		if readActs[1].ResultIsError || !strings.Contains(readActs[1].ResultContent, "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY") || !strings.HasPrefix(readActs[1].ResultMetadata["version"], "sha256:") {
			t.Errorf("positive read(memory://global/topic.md) failed: %+v", readActs[1])
		}
		assertContainsAll(t, "new session sessA2 Layer 1", l1A2, "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")

		// Invariant #5: two fresh sessions under identical state must assemble byte-identical Layer 1.
		sessA3 := mustCreateID(t, srv, "/api/sessions", map[string]any{"project_id": projA, "active_model": home.ModelRef})
		if l1A3 := runTurnLayer1(t, srv, llm, sessA3, "verify cross-session Layer 1 determinism", "Deterministic."); l1A3 != l1A2 {
			t.Errorf("cross-session Layer 1 mismatch (dynamic timestamp or session ID leaked into Layer 1)")
		}

		l1B1, actsB1 := runToolTurn(t, srv, llm, sessB1, "read project A notes from project B", 2000, []harness.MockToolCall{
			{ID: "call_mem_cross_proj", Name: "read", Args: map[string]any{"path": "memory://project/notes.md"}},
		}, "Blocked: notes.md not found in project B.", "Confirmed project B isolation.")
		if !actsB1[0].ResultIsError || actsB1[0].ResultMetadata["error_code"] != "not_found" || strings.Contains(actsB1[0].ResultContent, "PROJ_A_NOTES_V1_CANARY") {
			t.Errorf("project B cross-project read must fail with not_found and zero leak: %+v", actsB1[0])
		}
		// 45B header + 84*301B lines (0..83) = 25,329B <= 25KiB (25,600B); line 84 pushes total to 25,630B > 25KiB.
		assertContainsAll(t, "sessB1 Layer 1", l1B1, "GLOBAL_MEM_HEAD_CANARY_2E", "PROJ_B_MEM_HEAD_CANARY_2E", "projb-083-")
		assertOmitsAll(t, "sessB1 Layer 1", l1B1, "PROJ_A_MEM_INITIAL_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY", "projb-084-", "PROJ_B_MEM_25K_TAIL_TRUNCATED_CANARY_2E")
		assertScopedTruncationHint(t, "sessB1 >25KiB project MEMORY.md", l1B1, "PROJ_B_MEM_HEAD_CANARY_2E", "GLOBAL_MEM_HEAD_CANARY_2E")

		sessNoProj := srv.CreateSession(t, home.ModelRef)
		_, noProjActs := runToolTurn(t, srv, llm, sessNoProj, "try project memory without project", 1200, []harness.MockToolCall{
			{ID: "call_mem_noproj", Name: "read", Args: map[string]any{"path": "memory://project/notes.md"}},
		}, "Blocked: no project attached; use global memory.", "Confirmed projectless session error.")
		if !noProjActs[0].ResultIsError || noProjActs[0].ResultMetadata["error_code"] == "capability_unavailable" || !strings.Contains(strings.ToLower(noProjActs[0].ResultContent), "global") {
			t.Errorf("projectless read(memory://project/...) must guide caller to global without capability_unavailable: %+v", noProjActs[0])
		}

		wsRebind := t.TempDir()
		writeRelFile(t, wsRebind, "AGENTS.md", "REBIND_REFRESH_AGENTS_CANARY_2E\n")
		srv.BindSessionWorkspace(t, sessA1, wsRebind)
		l1AfterRebind := runTurnLayer1(t, srv, llm, sessA1, "verify rebind refreshes Layer 1", "Rebound.")
		if l1AfterRebind == l1A1Turn1 {
			t.Errorf("workspace rebind failed to refresh sessA1 Layer 1")
		}
		assertContainsAll(t, "post-rebind Layer 1", l1AfterRebind, "REBIND_REFRESH_AGENTS_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")

		var curProjA struct {
			Content string `json:"content"`
			Version string `json:"version"`
		}
		if st, raw := srv.DoJSON(t, http.MethodGet, "/api/memory/file?scope=project&project_id="+url.QueryEscape(projA)+"&path=MEMORY.md", nil, &curProjA); st != http.StatusOK {
			t.Fatalf("GET project A MEMORY.md status=%d body=%s", st, string(raw))
		}
		mustPutMemory(t, srv, map[string]any{
			"scope": "project", "project_id": projA, "path": "MEMORY.md",
			"content": curProjA.Content + "\nPROJ_A_MEM_POST_COMPACT_CANARY_2E\n", "expected_version": curProjA.Version,
		})

		padText := strings.Repeat("compact-padding-line-0123456789abcdef\n", 260)
		for i, pt := range []int{6000, 11000} {
			reqStart := len(llm.Requests())
			llm.Enqueue(harness.ScriptStep{Text: fmt.Sprintf("Ack pad %d:\n%s", i+1, padText), PromptTokens: pt})
			if r, _ := srv.SendAndWaitRun(t, sessA1, fmt.Sprintf("Pad turn %d:\n%s", i+1, padText), 20*time.Second); r.Status != "completed" {
				t.Fatalf("pad turn %d status=%s err=%s", i+1, r.Status, r.ErrorMessage)
			}
			if wireSystemPrompt(t, llm.Requests()[reqStart].Body) != l1AfterRebind {
				t.Errorf("pad turn %d mutated Layer 1 before /compact", i+1)
			}
		}

		_ = runManualCompact(t, srv, llm, sessA1, "2e-refresh", "## Summary\nCompacted before Layer 1 refresh.", 3000)
		l1AfterCompact := runTurnLayer1(t, srv, llm, sessA1, "verify /compact refreshes Layer 1", "Refreshed.")
		if l1AfterCompact == l1AfterRebind {
			t.Errorf("/compact failed to refresh sessA1 Layer 1")
		}
		assertContainsAll(t, "post-compact Layer 1", l1AfterCompact, "PROJ_A_MEM_POST_COMPACT_CANARY_2E")

		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("secret_hard_block_http_and_tools_without_false_positive", func(t *testing.T) {
		// Non-prefix literal key verifies Layer 2 auth.json exact matching independent of static regexes.
		const (
			literalProviderKey = "eri-provider-literal-token-9f8e7d6c5b4a3210"
			safeEnvDoc         = "# Env Notes\nExport OPENAI_API_KEY=${OPENAI_API_KEY} and GITHUB_TOKEN in your shell.\n"
		)
		ghpSecret := "ghp_" + "1234567890abcdef1234567890abcdef1234"
		pemSecret := "-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQCtest\n-----END " + "PRIVATE KEY-----\n"

		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{APIKey: literalProviderKey})
		globalDir := filepath.Join(home.HomeDir, "memory", "global")

		if res := mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "env-guide.md", "content": safeEnvDoc}); !res.Created || !strings.HasPrefix(res.Version, "sha256:") {
			t.Errorf("safe env guide PUT unexpected response: %+v", res)
		}
		for _, tc := range []struct {
			name, path, probe string
			body              map[string]any
		}{
			{"http_ghp_token", "bad-ghp.md", ghpSecret, map[string]any{"scope": "global", "path": "bad-ghp.md", "content": "token: " + ghpSecret + "\n"}},
			{"http_pem_key", "bad-pem.md", "MIIEvQIBADANBgkqhkiG9w0", map[string]any{"scope": "global", "path": "bad-pem.md", "content": pemSecret}},
			{"http_auth_literal", "bad-auth.md", literalProviderKey, map[string]any{"scope": "global", "path": "bad-auth.md", "content": "key=" + literalProviderKey + "\n"}},
			// Secret check must run before optimistic-lock conflict draft saving so secrets never land in .conflict files.
			{"http_conflict_draft_bypass", "", ghpSecret, map[string]any{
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
		if drafts := listConflictFiles(t, globalDir); len(drafts) != 0 {
			t.Errorf("secret-bearing conflict PUT must not write .conflict drafts: %v", drafts)
		}

		mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "tool-target.md", "content": "SAFE_TOOL_BASELINE_2E\n"})
		sessID := srv.CreateSession(t, home.ModelRef)
		_, actsSec := runToolTurn(t, srv, llm, sessID, "attempt secret memory writes", 1200, []harness.MockToolCall{
			{ID: "call_sec_ghp", Name: "write", Args: map[string]any{"path": "memory://global/tool-ghp.md", "content": "gh=" + ghpSecret}},
			{ID: "call_sec_pem", Name: "write", Args: map[string]any{"path": "memory://global/tool-pem.md", "content": pemSecret}},
			{ID: "call_sec_auth", Name: "edit", Args: map[string]any{
				"path": "memory://global/tool-target.md", "old_text": "SAFE_TOOL_BASELINE_2E", "new_text": "key=" + literalProviderKey,
			}},
		}, "Blocked by secret detection.", "Confirmed secret writes rejected.")
		for i, probe := range []string{ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey} {
			if !actsSec[i].ResultIsError || actsSec[i].ResultMetadata["error_code"] != "secret_detected" || strings.Contains(actsSec[i].ResultContent, probe) {
				t.Errorf("secret tool call[%d] must fail with secret_detected and zero plaintext echo: %+v", i, actsSec[i])
			}
		}

		_, actsSafe := runToolTurn(t, srv, llm, sessID, "save safe env guide via tool", 1200, []harness.MockToolCall{
			{ID: "call_safe_tool", Name: "write", Args: map[string]any{"path": "memory://global/tool-safe.md", "content": safeEnvDoc}},
		}, "Saved safe env guide.")
		if actsSafe[0].ResultIsError {
			t.Fatalf("safe tool write failed: %+v", actsSafe[0])
		}
		assertFileEquals(t, filepath.Join(globalDir, "tool-safe.md"), safeEnvDoc)
		assertFileEquals(t, filepath.Join(globalDir, "tool-target.md"), "SAFE_TOOL_BASELINE_2E\n")

		llm.AssertDrained(t)
		srv.Stop()
		assertSecretHardening(t, home.HomeDir, srv.Logs(), ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey)
	})

	t.Run("version_lock_conflict_draft_and_true_delete_forgetting", func(t *testing.T) {
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{})
		globalDir := filepath.Join(home.HomeDir, "memory", "global")

		r1 := mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "prefs.md", "content": "V1_PREFS_CONTENT\n", "create_only": true})
		if !r1.Created || !strings.HasPrefix(r1.Version, "sha256:") {
			t.Fatalf("create prefs.md unexpected response: %+v", r1)
		}
		assertPutConflict(t, srv, map[string]any{"scope": "global", "path": "prefs.md", "content": "MISSING_VER\n"}, r1.Version, "V1_PREFS_CONTENT\n")
		if drafts := listConflictFiles(t, globalDir); len(drafts) != 0 {
			t.Errorf("409 without save_conflict_draft created drafts: %v", drafts)
		}

		r2 := mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "prefs.md", "content": "V2_PREFS_CONTENT\n", "expected_version": r1.Version})
		if r2.Created || r2.Version == "" || r2.Version == r1.Version {
			t.Fatalf("update prefs.md unexpected response: %+v", r2)
		}
		if !hasMemoryItem(listMemory(t, srv, "scope=global"), "prefs.md", r2.Version) {
			t.Errorf("GET /api/memory?scope=global missing prefs.md version=%s", r2.Version)
		}
		staleDetails := assertPutConflict(t, srv, map[string]any{
			"scope": "global", "path": "prefs.md", "content": "HUMAN_CONFLICT_DRAFT_CONTENT\n",
			"expected_version": r1.Version, "save_conflict_draft": true,
		}, r2.Version, "V2_PREFS_CONTENT\n")
		draftRel, _ := staleDetails["conflict_draft_path"].(string)
		if !strings.HasPrefix(draftRel, "prefs.conflict-") || !strings.HasSuffix(draftRel, ".md") {
			t.Errorf("invalid conflict_draft_path=%q, want prefs.conflict-<short_id>.md", draftRel)
		} else {
			assertFileEquals(t, filepath.Join(globalDir, filepath.FromSlash(draftRel)), "HUMAN_CONFLICT_DRAFT_CONTENT\n")
		}
		conflictsBeforeTool := listConflictFiles(t, globalDir)
		if len(conflictsBeforeTool) != 1 {
			t.Errorf("expected 1 human conflict draft, found %v", conflictsBeforeTool)
		}

		sessID := srv.CreateSession(t, home.ModelRef)
		_, confActs := runToolTurn(t, srv, llm, sessID, "attempt conflicting writes and edit on prefs.md", 1200, []harness.MockToolCall{
			{ID: "call_conf_missing", Name: "write", Args: map[string]any{"path": "memory://global/prefs.md", "content": "MODEL_NO_VER\n"}},
			{ID: "call_conf_stale", Name: "write", Args: map[string]any{"path": "memory://global/prefs.md", "content": "MODEL_STALE_VER\n", "expected_version": r1.Version}},
			{ID: "call_conf_edit_stale", Name: "edit", Args: map[string]any{
				"path": "memory://global/prefs.md", "old_text": "V2_PREFS_CONTENT", "new_text": "MODEL_STALE_EDIT", "expected_version": r1.Version,
			}},
		}, "Blocked by version conflict.", "Confirmed version conflict rejected.")
		for i, act := range confActs {
			if !act.ResultIsError || act.ResultMetadata["error_code"] != "version_conflict" || act.ResultMetadata["current_version"] != r2.Version {
				t.Errorf("tool conflict[%d] want error_code=version_conflict current_version=%q, got %+v", i, r2.Version, act)
			}
		}
		if after := listConflictFiles(t, globalDir); !slices.Equal(after, conflictsBeforeTool) {
			t.Errorf("tool write conflict created .conflict files: before=%v after=%v", conflictsBeforeTool, after)
		}
		assertFileEquals(t, filepath.Join(globalDir, "prefs.md"), "V2_PREFS_CONTENT\n")

		assertAPIError(t, srv, http.MethodDelete, "/api/memory/file?scope=global&path=prefs.md", nil, http.StatusBadRequest, "invalid_input")
		staleQ := url.Values{"scope": {"global"}, "path": {"prefs.md"}, "expected_version": {r1.Version}}.Encode()
		assertAPIError(t, srv, http.MethodDelete, "/api/memory/file?"+staleQ, nil, http.StatusConflict, "conflict")
		validQ := url.Values{"scope": {"global"}, "path": {"prefs.md"}, "expected_version": {r2.Version}}.Encode()
		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/memory/file?"+validQ, nil, nil); st != http.StatusNoContent {
			t.Fatalf("valid DELETE status=%d body=%s, want 204", st, string(raw))
		}
		assertNotExists(t, "deleted prefs.md", filepath.Join(globalDir, "prefs.md"))
		if hasMemoryItem(listMemory(t, srv, "scope=global"), "prefs.md", "") {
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
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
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

func startKnowledgeEnv(t *testing.T, cfg harness.HomeConfig) (*harness.MockLLM, *harness.Home, *harness.Server) {
	t.Helper()
	llm := harness.NewMockLLM(t)
	cfg.BaseURL = llm.URL
	home := harness.NewIsolatedHome(t, cfg)
	return llm, home, harness.StartServer(t, home)
}

func wireSystemPrompt(t *testing.T, body []byte) string {
	t.Helper()
	var parts []string
	for _, m := range decodeWireMessages(t, body) {
		if m.Role == "system" || m.Role == "developer" {
			parts = append(parts, wireMessageText(m.Content))
		}
	}
	return strings.Join(parts, "\n")
}

func runTurnLayer1(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID, userText, reply string) string {
	t.Helper()
	reqStart := len(llm.Requests())
	llm.Enqueue(harness.ScriptStep{Text: reply, PromptTokens: 1200})
	if run, _ := srv.SendAndWaitRun(t, sessID, userText, 20*time.Second); run.Status != "completed" {
		t.Fatalf("turn %q status=%s err=%s", userText, run.Status, run.ErrorMessage)
	}
	reqs := llm.Requests()[reqStart:]
	if len(reqs) == 0 {
		t.Fatalf("turn %q captured 0 wire requests", userText)
	}
	// Check the entire wire JSON (including tools schemas) so removed skill:// protocol cannot linger anywhere.
	if bytes.Contains(reqs[0].Body, []byte("skill://")) {
		t.Errorf("turn %q wire request body (messages/tools) still contains legacy skill://", userText)
	}
	return wireSystemPrompt(t, reqs[0].Body)
}

func runToolTurn(t *testing.T, srv *harness.Server, llm *harness.MockLLM, sessID, userText string, promptTokens int, calls []harness.MockToolCall, closings ...string) (string, []harness.ActionDTO) {
	t.Helper()
	reqStart := len(llm.Requests())
	steps := make([]harness.ScriptStep, 0, 1+len(closings))
	steps = append(steps, harness.ScriptStep{ToolCalls: calls, PromptTokens: promptTokens})
	for i, c := range closings {
		steps = append(steps, harness.ScriptStep{Text: c, PromptTokens: promptTokens + 200*(i+1)})
	}
	llm.Enqueue(steps...)
	run, acts := srv.SendAndWaitRun(t, sessID, userText, 20*time.Second)
	if run.Status != "completed" || len(acts) != len(calls) {
		t.Fatalf("tool turn %q failed: run=%+v actions=%d want=%d", userText, run, len(acts), len(calls))
	}
	reqs := llm.Requests()[reqStart:]
	if len(reqs) == 0 {
		t.Fatalf("tool turn %q captured 0 wire requests", userText)
	}
	return wireSystemPrompt(t, reqs[0].Body), acts
}

func mustCreateID(t *testing.T, srv *harness.Server, path string, body map[string]any) string {
	t.Helper()
	var resp struct {
		ID string `json:"id"`
	}
	if st, raw := srv.DoJSON(t, http.MethodPost, path, body, &resp); st != http.StatusCreated || resp.ID == "" {
		t.Fatalf("POST %s status=%d body=%s", path, st, string(raw))
	}
	return resp.ID
}

func mustPutMemory(t *testing.T, srv *harness.Server, body map[string]any) memoryPutResponse {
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

func hasMemoryItem(items []memoryItemDTO, path, wantVer string) bool {
	return slices.ContainsFunc(items, func(it memoryItemDTO) bool {
		return it.Path == path && (wantVer == "" || it.Version == wantVer)
	})
}

func assertAPIError(t *testing.T, srv *harness.Server, method, path string, body any, wantStatus int, wantCode string) {
	t.Helper()
	var errEnv apiErrorEnvelope
	if st, raw := srv.DoJSON(t, method, path, body, &errEnv); st != wantStatus || errEnv.Error.Code != wantCode {
		t.Errorf("%s %s status=%d code=%q body=%s, want %d %s", method, path, st, errEnv.Error.Code, string(raw), wantStatus, wantCode)
	}
}

func assertPutConflict(t *testing.T, srv *harness.Server, body map[string]any, wantVer, wantContent string) map[string]any {
	t.Helper()
	var errEnv apiErrorEnvelope
	st, raw := srv.DoJSON(t, http.MethodPut, "/api/memory/file", body, &errEnv)
	if st != http.StatusConflict || errEnv.Error.Code != "conflict" ||
		errEnv.Error.Details["current_version"] != wantVer || errEnv.Error.Details["current_content"] != wantContent {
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
	archLine := ""
	if archived {
		archLine = "archived: true\n"
	}
	return writeRelFile(t, skillsRoot, name+"/SKILL.md", fmt.Sprintf("---\nname: %s\ndescription: %s\n%s---\n\n# %s\n", name, desc, archLine, name))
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
	if len(matched) != 1 || matched[0].Source != wantSrc || matched[0].Description != wantDesc ||
		matched[0].Archived != wantArchived || !sameCleanPath(matched[0].Path, wantPath) {
		t.Errorf("%s: skill %q matched=%+v, want single {source:%q desc:%q path:%q archived:%v}", label, name, matched, wantSrc, wantDesc, wantPath, wantArchived)
	}
}

func cleanEvalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

func assertContainsRealPath(t *testing.T, label, text, expectedPath string) {
	t.Helper()
	resolved := cleanEvalPath(expectedPath)
	for _, cand := range []string{expectedPath, filepath.ToSlash(expectedPath), resolved, filepath.ToSlash(resolved)} {
		if strings.Contains(text, cand) {
			return
		}
	}
	t.Errorf("%s missing real local path %q", label, expectedPath)
}

func assertScopedTruncationHint(t *testing.T, label, text, startAnchor, stopAnchor string) {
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
	lower := strings.ToLower(section)
	for _, cue := range []string{"offset=", "truncat", "截断"} {
		if strings.Contains(lower, cue) {
			return
		}
	}
	t.Errorf("%s missing deterministic truncation hint inside memory section", label)
}

func snapshotDirFiles(t *testing.T, dir string) map[string]fileSnap {
	t.Helper()
	out := map[string]fileSnap{}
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
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = fileSnap{Body: raw, ModTime: info.ModTime()}
		return nil
	}); err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return out
}

func listConflictFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.Contains(e.Name(), ".conflict-") {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out
}

func assertDirTreeClean(t *testing.T, dir string, forbiddenTokens, forbiddenNames []string) {
	t.Helper()
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return
	}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		for _, fn := range forbiddenNames {
			if strings.EqualFold(d.Name(), fn) {
				t.Errorf("forbidden file %s found under %s", path, dir)
			}
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		for _, tok := range forbiddenTokens {
			if tok != "" && bytes.Contains(raw, []byte(tok)) {
				t.Errorf("forbidden token %q found in %s", tok, path)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", dir, err)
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
	scanQueryForForbidden(t, db, "actions result columns", `SELECT COALESCE(result_content,''), COALESCE(result_summary,''), COALESCE(error_message,'') FROM actions`, probes)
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
