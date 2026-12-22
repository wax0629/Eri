//go:build eval

package acceptance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
		var memList struct {
			Items []json.RawMessage `json:"items"`
		}
		if st, raw := srv.DoJSON(t, http.MethodGet, "/api/memory?scope=global", nil, &memList); st != http.StatusOK || memList.Items == nil {
			t.Errorf("GET /api/memory?scope=global status=%d body=%s, want 200 with non-null items", st, string(raw))
		}
		_ = getSkills(t, srv, "")
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("workspace_agents_md_and_skills_bind_unbind_and_isolation", func(t *testing.T) {
		llm, home, srv := startKnowledgeEnv(t, harness.HomeConfig{})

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
		if sk := getSkills(t, srv, "session_id="+sessScratch); sk.AgentsMD.Loaded || hasSkill(sk.Items, "scratch-skill") {
			t.Errorf("unbound scratch session must not load AGENTS.md or skills: %+v", sk)
		}
		l1Scratch := runTurnLayer1(t, srv, llm, sessScratch, "check scratch isolation", "Scratch ok.")
		assertOmitsAll(t, "scratch Layer 1", l1Scratch, "SCRATCH_AGENTS_FORBIDDEN_CANARY", "scratch-skill", "SCRATCH_SKILL_FORBIDDEN_DESC")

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
		assertOmitsAll(t, "no-AGENTS Layer 1", l1NoAgents, "CLAUDE_FALLBACK_FORBIDDEN_CANARY", "GEMINI_FALLBACK_FORBIDDEN_CANARY", "SUBDIR_AGENTS_FORBIDDEN_CANARY")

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
		assertOmitsAll(t, "bound Layer 1", l1Bound, "BOUND_CLAUDE_IGNORED_CANARY", "BOUND_SUBDIR_IGNORED_CANARY", "skill://")

		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/sessions/"+sessBound+"/workspace", nil, nil); st != http.StatusNoContent {
			t.Fatalf("DELETE session workspace status=%d body=%s, want 204", st, string(raw))
		}
		if sk := getSkills(t, srv, "session_id="+sessBound); sk.AgentsMD.Loaded || hasSkill(sk.Items, "ws-only-skill") {
			t.Errorf("unbound session still exposes previous AGENTS.md or project skill: %+v", sk)
		}
		l1AfterUnbind := runTurnLayer1(t, srv, llm, sessBound, "check after unbind", "Unbound ok.")
		assertOmitsAll(t, "post-unbind Layer 1", l1AfterUnbind, "BOUND_ROOT_AGENTS_CANARY_2E", "ws-only-skill", "WORKSPACE_ONLY_SKILL_DESC_2E")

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
		srv.Stop()
		time.Sleep(25 * time.Millisecond)

		srv = harness.StartServer(t, home)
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

		reqStart := len(llm.Requests())
		llm.Enqueue(
			harness.ScriptStep{
				ToolCalls: []harness.MockToolCall{
					{ID: "call_mem_write_a", Name: "write", Args: map[string]any{"path": "memory://project/notes.md", "content": "PROJ_A_NOTES_V1_CANARY\n"}},
					{ID: "call_mem_edit_a", Name: "edit", Args: map[string]any{
						"path": "memory://project/MEMORY.md", "old_text": "PROJ_A_MEM_INITIAL_CANARY_2E",
						"new_text": "PROJ_A_MEM_INITIAL_CANARY_2E\nPROJ_A_MEM_UPDATED_BY_TOOL_CANARY",
					}},
				},
				PromptTokens: 1500,
			},
			harness.ScriptStep{Text: "Updated project A memory.", PromptTokens: 1800},
		)
		runA1, actsA1 := srv.SendAndWaitRun(t, sessA1, "write project notes and edit project MEMORY.md", 20*time.Second)
		if runA1.Status != "completed" || len(actsA1) != 2 || actsA1[0].ResultIsError || actsA1[1].ResultIsError {
			t.Fatalf("sessA1 memory tool run failed: run=%+v actions=%+v", runA1, actsA1)
		}
		l1A1Turn1 := wireSystemPrompt(t, llm.Requests()[reqStart].Body)
		assertContainsAll(t, "sessA1 turn1 Layer 1", l1A1Turn1, "GLOBAL_MEM_HEAD_CANARY_2E", "PROJ_A_MEM_INITIAL_CANARY_2E")
		assertOmitsAll(t, "sessA1 turn1 Layer 1", l1A1Turn1, "global-line-201", "GLOBAL_MEM_TAIL_TRUNCATED_CANARY_2E", "GLOBAL_TOPIC_NOT_AUTOINJECTED_CANARY", "PROJ_B_MEM_HEAD_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")
		assertTruncationHint(t, "sessA1 >200-line global MEMORY.md", l1A1Turn1)

		// Same session must keep Layer 1 byte-identical after tool writes so Prompt Cache stays intact.
		l1A1Turn2 := runTurnLayer1(t, srv, llm, sessA1, "confirm Layer 1 cache lock", "Still locked.")
		if l1A1Turn2 != l1A1Turn1 {
			t.Errorf("sessA1 Turn 2 Layer 1 mutated after tool memory write")
		}
		assertOmitsAll(t, "sessA1 turn2 Layer 1", l1A1Turn2, "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")

		sessA2 := mustCreateID(t, srv, "/api/sessions", map[string]any{"project_id": projA, "active_model": home.ModelRef})
		l1A2 := runTurnLayer1(t, srv, llm, sessA2, "verify new session inherits updated memory", "Inherited.")
		assertContainsAll(t, "new session sessA2 Layer 1", l1A2, "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY")

		reqStart = len(llm.Requests())
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_mem_cross_proj", Name: "read", Args: map[string]any{"path": "memory://project/notes.md"}}}, PromptTokens: 2000},
			harness.ScriptStep{Text: "Blocked: notes.md not found in project B.", PromptTokens: 2200},
			harness.ScriptStep{Text: "Confirmed project B isolation.", PromptTokens: 2300},
		)
		runB1, actsB1 := srv.SendAndWaitRun(t, sessB1, "read project A notes from project B", 20*time.Second)
		if runB1.Status != "completed" || len(actsB1) != 1 || !actsB1[0].ResultIsError || strings.Contains(actsB1[0].ResultContent, "PROJ_A_NOTES_V1_CANARY") {
			t.Errorf("project B cross-project read must fail without leaking project A notes: run=%+v actions=%+v", runB1, actsB1)
		}
		l1B1 := wireSystemPrompt(t, llm.Requests()[reqStart].Body)
		assertContainsAll(t, "sessB1 Layer 1", l1B1, "GLOBAL_MEM_HEAD_CANARY_2E", "PROJ_B_MEM_HEAD_CANARY_2E")
		assertOmitsAll(t, "sessB1 Layer 1", l1B1, "PROJ_A_MEM_INITIAL_CANARY_2E", "PROJ_A_MEM_UPDATED_BY_TOOL_CANARY", "PROJ_B_MEM_25K_TAIL_TRUNCATED_CANARY_2E")
		assertTruncationHint(t, "sessB1 >25KiB project MEMORY.md", l1B1)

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
			reqStart = len(llm.Requests())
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

		if res := mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "env-guide.md", "content": safeEnvDoc}); !res.Created || !strings.HasPrefix(res.Version, "sha256:") {
			t.Errorf("safe env guide PUT unexpected response: %+v", res)
		}
		for _, tc := range []struct{ name, path, content, probe string }{
			{"http_ghp_token", "bad-ghp.md", "token: " + ghpSecret + "\n", ghpSecret},
			{"http_pem_key", "bad-pem.md", pemSecret, "MIIEvQIBADANBgkqhkiG9w0"},
			{"http_auth_literal", "bad-auth.md", "key=" + literalProviderKey + "\n", literalProviderKey},
		} {
			var errEnv apiErrorEnvelope
			st, raw := srv.DoJSON(t, http.MethodPut, "/api/memory/file", map[string]any{"scope": "global", "path": tc.path, "content": tc.content}, &errEnv)
			if rule, _ := errEnv.Error.Details["rule"].(string); st != http.StatusUnprocessableEntity || errEnv.Error.Code != "secret_detected" || strings.TrimSpace(rule) == "" {
				t.Errorf("%s: status=%d code=%q body=%s, want 422 secret_detected with details.rule", tc.name, st, errEnv.Error.Code, string(raw))
			}
			if bytes.Contains(raw, []byte(tc.probe)) {
				t.Errorf("%s: 422 response leaked plaintext secret", tc.name)
			}
			if _, err := os.Stat(filepath.Join(home.HomeDir, "memory", "global", tc.path)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: rejected file persisted on disk (err=%v)", tc.name, err)
			}
		}

		mustPutMemory(t, srv, map[string]any{"scope": "global", "path": "tool-target.md", "content": "SAFE_TOOL_BASELINE_2E\n"})
		sessID := srv.CreateSession(t, home.ModelRef)
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "call_sec_ghp", Name: "write", Args: map[string]any{"path": "memory://global/tool-ghp.md", "content": "gh=" + ghpSecret}},
				{ID: "call_sec_pem", Name: "write", Args: map[string]any{"path": "memory://global/tool-pem.md", "content": pemSecret}},
				{ID: "call_sec_auth", Name: "edit", Args: map[string]any{
					"path": "memory://global/tool-target.md", "old_text": "SAFE_TOOL_BASELINE_2E", "new_text": "key=" + literalProviderKey,
				}},
			}},
			harness.ScriptStep{Text: "Blocked by secret detection."},
			harness.ScriptStep{Text: "Confirmed secret writes rejected."},
		)
		runSec, actsSec := srv.SendAndWaitRun(t, sessID, "attempt secret memory writes", 20*time.Second)
		if runSec.Status != "completed" || len(actsSec) != 3 {
			t.Fatalf("secret tool run failed: run=%+v actions=%d", runSec, len(actsSec))
		}
		for i, probe := range []string{ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey} {
			if !actsSec[i].ResultIsError || strings.Contains(actsSec[i].ResultContent, probe) {
				t.Errorf("secret tool call[%d] must fail without echoing plaintext: %+v", i, actsSec[i])
			}
		}

		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{{ID: "call_safe_tool", Name: "write", Args: map[string]any{"path": "memory://global/tool-safe.md", "content": safeEnvDoc}}}},
			harness.ScriptStep{Text: "Saved safe env guide."},
		)
		if r, acts := srv.SendAndWaitRun(t, sessID, "save safe env guide via tool", 20*time.Second); r.Status != "completed" || len(acts) != 1 || acts[0].ResultIsError {
			t.Fatalf("safe tool write failed: run=%+v actions=%+v", r, acts)
		}
		if got, err := os.ReadFile(filepath.Join(home.HomeDir, "memory", "global", "tool-safe.md")); err != nil || string(got) != safeEnvDoc {
			t.Errorf("tool-safe.md missing or mismatch after safe write: err=%v content=%q", err, string(got))
		}
		if got, err := os.ReadFile(filepath.Join(home.HomeDir, "memory", "global", "tool-target.md")); err != nil || string(got) != "SAFE_TOOL_BASELINE_2E\n" {
			t.Errorf("tool-target.md corrupted after blocked edit: err=%v content=%q", err, string(got))
		}

		llm.AssertDrained(t)
		srv.Stop()
		// Memory files and server logs must stay clean (state.db messages legitimately store the model's tool_use arguments).
		assertDirTreeClean(t, filepath.Join(home.HomeDir, "memory"), []string{ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey}, nil)
		assertOmitsAll(t, "server logs", srv.Logs(), ghpSecret, "MIIEvQIBADANBgkqhkiG9w0", literalProviderKey)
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
		staleDetails := assertPutConflict(t, srv, map[string]any{
			"scope": "global", "path": "prefs.md", "content": "HUMAN_CONFLICT_DRAFT_CONTENT\n",
			"expected_version": r1.Version, "save_conflict_draft": true,
		}, r2.Version, "V2_PREFS_CONTENT\n")
		draftRel, _ := staleDetails["conflict_draft_path"].(string)
		if !strings.HasPrefix(draftRel, "prefs.conflict-") || !strings.HasSuffix(draftRel, ".md") {
			t.Errorf("invalid conflict_draft_path=%q, want prefs.conflict-<short_id>.md", draftRel)
		} else if got, err := os.ReadFile(filepath.Join(globalDir, filepath.FromSlash(draftRel))); err != nil || string(got) != "HUMAN_CONFLICT_DRAFT_CONTENT\n" {
			t.Errorf("conflict draft file %s mismatch: err=%v body=%q", draftRel, err, string(got))
		}
		conflictsBeforeTool := listConflictFiles(t, globalDir)
		if len(conflictsBeforeTool) != 1 {
			t.Errorf("expected 1 human conflict draft, found %v", conflictsBeforeTool)
		}

		sessID := srv.CreateSession(t, home.ModelRef)
		llm.Enqueue(
			harness.ScriptStep{ToolCalls: []harness.MockToolCall{
				{ID: "call_conf_missing", Name: "write", Args: map[string]any{"path": "memory://global/prefs.md", "content": "MODEL_NO_VER\n"}},
				{ID: "call_conf_stale", Name: "write", Args: map[string]any{"path": "memory://global/prefs.md", "content": "MODEL_STALE_VER\n", "expected_version": r1.Version}},
			}},
			harness.ScriptStep{Text: "Blocked by version conflict."},
			harness.ScriptStep{Text: "Confirmed version conflict rejected."},
		)
		if r, acts := srv.SendAndWaitRun(t, sessID, "attempt conflicting writes on prefs.md", 20*time.Second); r.Status != "completed" || len(acts) != 2 || !acts[0].ResultIsError || !acts[1].ResultIsError {
			t.Errorf("tool write conflicts must fail: run=%+v actions=%+v", r, acts)
		}
		if after := listConflictFiles(t, globalDir); !slices.Equal(after, conflictsBeforeTool) {
			t.Errorf("tool write conflict created .conflict files: before=%v after=%v", conflictsBeforeTool, after)
		}
		if got, err := os.ReadFile(filepath.Join(globalDir, "prefs.md")); err != nil || string(got) != "V2_PREFS_CONTENT\n" {
			t.Errorf("prefs.md mutated by conflicting tool writes: err=%v body=%q", err, string(got))
		}

		var delErr, notFoundErr apiErrorEnvelope
		staleQ := url.Values{"scope": {"global"}, "path": {"prefs.md"}, "expected_version": {r1.Version}}.Encode()
		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/memory/file?"+staleQ, nil, &delErr); st != http.StatusConflict || delErr.Error.Code != "conflict" {
			t.Errorf("stale DELETE status=%d code=%q body=%s, want 409 conflict", st, delErr.Error.Code, string(raw))
		}
		validQ := url.Values{"scope": {"global"}, "path": {"prefs.md"}, "expected_version": {r2.Version}}.Encode()
		if st, raw := srv.DoJSON(t, http.MethodDelete, "/api/memory/file?"+validQ, nil, nil); st != http.StatusNoContent {
			t.Fatalf("valid DELETE status=%d body=%s, want 204", st, string(raw))
		}
		if _, err := os.Stat(filepath.Join(globalDir, "prefs.md")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("prefs.md still exists on disk after DELETE (err=%v)", err)
		}
		if st, raw := srv.DoJSON(t, http.MethodGet, "/api/memory/file?scope=global&path=prefs.md", nil, &notFoundErr); st != http.StatusNotFound || notFoundErr.Error.Code != "not_found" {
			t.Errorf("GET deleted prefs.md status=%d code=%q body=%s, want 404 not_found", st, notFoundErr.Error.Code, string(raw))
		}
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
	return wireSystemPrompt(t, reqs[0].Body)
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
	if st, raw := srv.DoJSON(t, http.MethodGet, path, nil, &resp); st != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s, want 200", path, st, string(raw))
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

func assertTruncationHint(t *testing.T, label, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, cue := range []string{"offset=", "truncat", "截断", "read("} {
		if strings.Contains(lower, cue) {
			return
		}
	}
	t.Errorf("%s missing deterministic truncation hint", label)
}

func snapshotDirFiles(t *testing.T, dir string) map[string]fileSnap {
	t.Helper()
	out := map[string]fileSnap{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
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
	})
	if err != nil {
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
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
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
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}
