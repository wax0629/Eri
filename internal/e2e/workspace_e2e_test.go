//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

// capturingReplayProvider wraps a deterministic $0 ReplayProvider while recording every
// GenerateRequest observed so E2E tests can assert Layer 1 byte stability (#5 §3.2 #5).
type capturingReplayProvider struct {
	inner *model.ReplayProvider
	mu    sync.Mutex
	reqs  []model.GenerateRequest
}

func (p *capturingReplayProvider) Name() string { return p.inner.Name() }

func (p *capturingReplayProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.mu.Lock()
	cp := *req
	cp.Messages = model.CloneMessages(req.Messages)
	cp.Tools = slices.Clone(req.Tools)
	p.reqs = append(p.reqs, cp)
	p.mu.Unlock()
	return p.inner.Stream(ctx, req)
}

func (p *capturingReplayProvider) Requests() []model.GenerateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}

func e2eJSONRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal tool input: %v", err)
	}
	return raw
}

func waitE2ERunTerminal(t *testing.T, api *e2eAPIClient, sessionID, eventID string) (string, store.RunStatus) {
	t.Helper()
	type inboxDTO struct {
		Status store.InboxEventStatus `json:"status"`
		RunID  string                 `json:"run_id"`
	}
	type runDTO struct {
		ID     string          `json:"id"`
		Status store.RunStatus `json:"status"`
	}

	deadline := time.Now().Add(slice1WaitTimeout)
	var runID string
	for time.Now().Before(deadline) {
		if runID == "" {
			raw, _ := api.doJSON(t, http.MethodGet, "/api/inbox/"+eventID, nil, http.StatusOK)
			ev := mustDecodeJSON[inboxDTO](t, raw)
			if ev.RunID != "" {
				runID = ev.RunID
			}
		}
		if runID != "" {
			raw, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
			r := mustDecodeJSON[runDTO](t, raw)
			if r.Status.IsTerminal() {
				return r.ID, r.Status
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for session %s event %s (run=%q) to reach terminal status", sessionID, eventID, runID)
	return "", ""
}

type wsE2ERunActionsDTO struct {
	RunID   string `json:"run_id"`
	Actions []struct {
		ID             string            `json:"id"`
		StepNo         int               `json:"step_no"`
		ToolName       string            `json:"tool_name"`
		ResolvedTarget string            `json:"resolved_target"`
		SideEffect     bool              `json:"side_effect"`
		State          store.ActionState `json:"state"`
		ResultContent  string            `json:"result_content"`
		ResultIsError  bool              `json:"result_is_error"`
		ResultMetadata map[string]string `json:"result_metadata"`
		EditDiffRef    string            `json:"edit_diff_ref"`
	} `json:"actions"`
}

// TestE2EWorkspaceLifecycleToolsConflictAndRevoke exercises the complete offline $0 Slice 2A
// closed loop through production host assembly (cli.NewHostRuntime + server.WithWorkspace)
// aligned with #148 (pi-style unfenced file tools, automatic scratch dir, narrowed trust):
//  1. Unbound session gets an automatic scratch working directory for relative tool paths and can
//     read/write absolute host paths outside the scratch directory;
//  2. Binding a project directory WITHOUT trusting unlocks project-relative read/write/edit and
//     HTTP GET /files & /files/content immediately, persisting ACCEPTED + edit_diff_ref;
//  3. External concurrent disk modification triggers optimistic version conflict on edit/write
//     without overwriting the external content (Issue #5 §3.2 #8);
//  4. Granting and revoking trust updates persisted trust state (for rule/Skill loading) without
//     blocking HTTP /files* or subsequent model tool calls;
//  5. Layer 1 base system prompt and sorted tool declarations remain byte-stable across all turns (#5 §3.2 #5).
func TestE2EWorkspaceLifecycleToolsConflictAndRevoke(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "ws-e2e-home")
	projDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside-note.txt")

	const (
		seedAppGo      = "package app\n\nconst Greeting = \"hello\"\n"
		editedAppGo    = "package app\n\nconst Greeting = \"hello eri\"\n"
		externalAppGo  = "package app\n\nconst Greeting = \"external-concurrent-edit\"\n"
		postRevokeApp  = "package app\n\nconst Greeting = \"edited-after-revoke\"\n"
		createdDocMD   = "# Notes\nCreated by Eri write tool.\n"
		scratchDraftMD = "# Scratch Draft\nAuto-provisioned per session.\n"
		outsideSeed    = "external host content\n"
	)
	if err := os.WriteFile(filepath.Join(projDir, "app.go"), []byte(seedAppGo), 0o600); err != nil {
		t.Fatalf("seed app.go: %v", err)
	}
	if err := os.WriteFile(outsideFile, []byte(outsideSeed), 0o600); err != nil {
		t.Fatalf("seed outsideFile: %v", err)
	}
	vSeed := workspace.ContentVersion([]byte(seedAppGo))
	vAfterEdit := workspace.ContentVersion([]byte(editedAppGo))
	vExternal := workspace.ContentVersion([]byte(externalAppGo))

	// Script all ReplayProvider turns across the 4 E2E runs:
	// - Run 1 (unbound session): turn 1 writes relative scratch draft + reads absolute outside file, turn 2 summarizes.
	// - Run 2 (bound untrusted project): turn 1 reads app.go, turn 2 writes docs/notes.md + edits app.go (vSeed), turn 3 summarizes.
	// - Run 3 (concurrent external modification): turn 1 edits + writes with stale vAfterEdit (both version_conflict), turn 2 reports conflict.
	// - Run 4 (trust revoked): turn 1 reads + edits app.go (both ACCEPTED since trust only gates rules/Skills), turn 2 summarizes.
	replay := &capturingReplayProvider{
		inner: model.NewReplayProvider([]model.ReplayTurn{
			// Run 1 Step 1: unbound session -> relative write lands in scratch dir; absolute read reaches outsideFile.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_scratch_w", ToolName: "write"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_scratch_w", ToolName: "write", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":    "draft.md",
						"content": scratchDraftMD,
					})},
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_abs_r", ToolName: "read"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_abs_r", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
						"path": outsideFile,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 1 Step 2: finish summary.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "scratch-and-absolute-ok"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
			// Run 2 Step 1: bound (untrusted) project read of app.go.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_read_1", ToolName: "read"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_read_1", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
						"path": "app.go",
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 2 Step 2: write(docs/notes.md) and edit(app.go) with expected_version.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_write_1", ToolName: "write"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_write_1", ToolName: "write", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":        "docs/notes.md",
						"content":     createdDocMD,
						"create_only": true,
					})},
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_edit_1", ToolName: "edit"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_edit_1", ToolName: "edit", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":             "app.go",
						"old_text":         `const Greeting = "hello"`,
						"new_text":         `const Greeting = "hello eri"`,
						"expected_version": vSeed,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 2 Step 3: finish summary.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "project-edits-complete"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
			// Run 3 Step 1: stale expected_version after external disk edit -> version_conflict on both edit & write.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_conflict_edit", ToolName: "edit"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_conflict_edit", ToolName: "edit", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":             "app.go",
						"old_text":         `const Greeting = "hello eri"`,
						"new_text":         `const Greeting = "clobber-attempt"`,
						"expected_version": vAfterEdit,
					})},
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_conflict_write", ToolName: "write"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_conflict_write", ToolName: "write", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":             "app.go",
						"content":          "package app\n// clobber\n",
						"expected_version": vAfterEdit,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 3 Step 2: report conflict.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "version-conflict-reported"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
			// Run 4 Step 1: after revoke-trust -> both read & edit still succeed (#148).
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_revoked_read", ToolName: "read"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_revoked_read", ToolName: "read", ToolInput: e2eJSONRaw(t, map[string]any{
						"path": "app.go",
					})},
					{Type: model.StreamEventToolUseStart, ToolUseID: "tu_revoked_edit", ToolName: "edit"},
					{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_revoked_edit", ToolName: "edit", ToolInput: e2eJSONRaw(t, map[string]any{
						"path":             "app.go",
						"old_text":         "external-concurrent-edit",
						"new_text":         "edited-after-revoke",
						"expected_version": vExternal,
					})},
					{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				},
			},
			// Run 4 Step 2: report completion.
			{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "post-revoke-edit-ok"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			},
		}),
	}

	host, err := cli.NewHostRuntime(
		home,
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", replay),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("cli.NewHostRuntime: %v", err)
	}
	if err := host.Runtime.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "https://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = host.Close()
		t.Fatalf("UpsertProvider: %v", err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		_ = host.Close()
		t.Fatalf("Runtime.Start: %v", err)
	}
	srv, err := server.New(host.Runtime, server.WithWorkspace(host.Workspace))
	if err != nil {
		_ = host.Close()
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		ts.Close()
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})

	api := newE2EAPIClient(ts.URL)

	// Verify GET /api/capabilities declares pkg/modules/workspace.
	caps := mustDecodeJSON[server.Capabilities](t, func() []byte {
		raw, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
		return raw
	}())
	if !slices.Contains(caps.Modules, workspace.CapabilityModule) {
		t.Fatalf("GET /api/capabilities modules = %v, want %q", caps.Modules, workspace.CapabilityModule)
	}

	// Create project and session.
	rawProj, _ := api.doJSON(t, http.MethodPost, "/api/projects", map[string]any{"name": "E2E Workspace Project"}, http.StatusCreated)
	proj := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawProj)

	rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"project_id":   proj.ID,
		"title":        "Workspace E2E Session",
		"active_model": "replay/r1",
	}, http.StatusCreated)
	sess := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawSess)

	sendTurn := func(idemKey, text string) (string, store.RunStatus) {
		raw, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
			"idempotency_key": idemKey,
			"text":            text,
		}, http.StatusAccepted)
		resp := mustDecodeJSON[struct {
			EventID string `json:"event_id"`
		}](t, raw)
		return waitE2ERunTerminal(t, api, sess.ID, resp.EventID)
	}

	// --- Phase 1: Unbound session uses automatic scratch dir & allows unfenced absolute paths (#148) ---
	rawSessWS, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID+"/workspace", nil, http.StatusOK)
	sessWS := mustDecodeJSON[struct {
		Bound          bool                   `json:"bound"`
		Source         workspace.BindingScope `json:"source"`
		RootPath       string                 `json:"root_path"`
		BlockingReason string                 `json:"blocking_reason"`
	}](t, rawSessWS)
	wantScratchDir := filepath.Join(home, "scratch", sess.ID)
	if sessWS.Bound || sessWS.Source != workspace.ScopeScratch || sessWS.RootPath != wantScratchDir || sessWS.BlockingReason != "" {
		t.Fatalf("Phase 1 session scratch status = %+v, want source=scratch root=%q", sessWS, wantScratchDir)
	}

	run1ID, run1Status := sendTurn("e2e-ws-1-scratch", "write draft.md and read outside file")
	if run1Status != store.RunStatusCompleted {
		t.Fatalf("Phase 1 scratch run status = %q, want completed", run1Status)
	}
	rawActs1, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run1ID+"/actions", nil, http.StatusOK)
	acts1 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs1)
	if len(acts1.Actions) != 2 ||
		acts1.Actions[0].State != store.ActionStateAccepted || acts1.Actions[0].ResultIsError || acts1.Actions[0].ResolvedTarget != "workspace:draft.md" ||
		acts1.Actions[1].State != store.ActionStateAccepted || acts1.Actions[1].ResultIsError || acts1.Actions[1].ResolvedTarget != "file:"+filepath.ToSlash(outsideFile) ||
		!strings.Contains(acts1.Actions[1].ResultContent, "external host content") {
		t.Fatalf("Phase 1 scratch+absolute actions = %+v", acts1.Actions)
	}
	if gotScratch, err := os.ReadFile(filepath.Join(wantScratchDir, "draft.md")); err != nil || string(gotScratch) != scratchDraftMD {
		t.Fatalf("scratch draft.md = (%q, %v), want %q", string(gotScratch), err, scratchDraftMD)
	}
	rawScratchFC, _ := api.doJSON(t, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=draft.md&session_id="+url.QueryEscape(sess.ID), nil, http.StatusOK)
	scratchFC := mustDecodeJSON[struct {
		Content string `json:"content"`
	}](t, rawScratchFC)
	if scratchFC.Content != scratchDraftMD {
		t.Fatalf("GET /files/content (scratch) = %+v, want %q", scratchFC, scratchDraftMD)
	}

	// --- Phase 2: Bind project WITHOUT trust -> read/write/edit modify project disk + GET /files works ---
	rawBound, _ := api.doJSON(t, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{
		"root_path": projDir,
	}, http.StatusOK)
	boundSt := mustDecodeJSON[struct {
		Bound          bool   `json:"bound"`
		Trusted        bool   `json:"trusted"`
		BlockingReason string `json:"blocking_reason"`
	}](t, rawBound)
	if !boundSt.Bound || boundSt.Trusted || boundSt.BlockingReason != "" {
		t.Fatalf("Phase 2 bound untrusted status = %+v, want bound=true trusted=false blocking_reason=\"\"", boundSt)
	}

	run2ID, run2Status := sendTurn("e2e-ws-2-project", "read app.go, create docs/notes.md, edit app.go")
	if run2Status != store.RunStatusCompleted {
		t.Fatalf("Phase 2 project run status = %q, want completed", run2Status)
	}

	// Verify real disk contents.
	gotAppDisk, err := os.ReadFile(filepath.Join(projDir, "app.go"))
	if err != nil || string(gotAppDisk) != editedAppGo {
		t.Fatalf("disk app.go = (%q, %v), want %q", string(gotAppDisk), err, editedAppGo)
	}
	gotDocDisk, err := os.ReadFile(filepath.Join(projDir, "docs", "notes.md"))
	if err != nil || string(gotDocDisk) != createdDocMD {
		t.Fatalf("disk docs/notes.md = (%q, %v), want %q", string(gotDocDisk), err, createdDocMD)
	}

	// Verify GET /api/projects/{id}/files and /files/content work without trust and reflect updates.
	rawTree, _ := api.doJSON(t, http.MethodGet, "/api/projects/"+proj.ID+"/files?recursive=true", nil, http.StatusOK)
	tree := mustDecodeJSON[struct {
		Entries []struct {
			RelPath string `json:"rel_path"`
		} `json:"entries"`
	}](t, rawTree)
	var rels []string
	for _, e := range tree.Entries {
		rels = append(rels, e.RelPath)
	}
	if !slices.Equal(rels, []string{"docs", "docs/notes.md", "app.go"}) {
		t.Fatalf("GET /files?recursive=true entries = %v, want [docs docs/notes.md app.go]", rels)
	}

	rawFC, _ := api.doJSON(t, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=app.go", nil, http.StatusOK)
	fc := mustDecodeJSON[struct {
		Content    string `json:"content"`
		Version    string `json:"version"`
		TotalLines int    `json:"total_lines"`
		IsBinary   bool   `json:"is_binary"`
		Truncated  bool   `json:"truncated"`
	}](t, rawFC)
	if fc.Content != editedAppGo || fc.Version != vAfterEdit || fc.TotalLines != 3 || fc.IsBinary || fc.Truncated {
		t.Fatalf("GET /files/content?path=app.go = %+v", fc)
	}

	// Verify persisted Actions: read/write/edit all ACCEPTED, write & edit carry non-empty edit_diff_ref.
	rawActs2, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run2ID+"/actions", nil, http.StatusOK)
	acts2 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs2)
	if len(acts2.Actions) != 3 {
		t.Fatalf("Phase 2 actions count = %d, want 3 (%+v)", len(acts2.Actions), acts2.Actions)
	}
	if acts2.Actions[0].ToolName != "read" || acts2.Actions[0].State != store.ActionStateAccepted || acts2.Actions[0].SideEffect || acts2.Actions[0].ResultIsError {
		t.Fatalf("read action = %+v", acts2.Actions[0])
	}
	if acts2.Actions[1].ToolName != "write" || acts2.Actions[1].State != store.ActionStateAccepted || !acts2.Actions[1].SideEffect || acts2.Actions[1].EditDiffRef == "" || acts2.Actions[1].ResultIsError {
		t.Fatalf("write action = %+v, want ACCEPTED with edit_diff_ref", acts2.Actions[1])
	}
	if acts2.Actions[2].ToolName != "edit" || acts2.Actions[2].State != store.ActionStateAccepted || !acts2.Actions[2].SideEffect || acts2.Actions[2].EditDiffRef == "" || acts2.Actions[2].ResultIsError {
		t.Fatalf("edit action = %+v, want ACCEPTED with edit_diff_ref", acts2.Actions[2])
	}

	// --- Phase 3: External concurrent modification -> optimistic version conflict rejects overwrite (#5 §3.2 #8) ---
	if err := os.WriteFile(filepath.Join(projDir, "app.go"), []byte(externalAppGo), 0o600); err != nil {
		t.Fatalf("external write app.go: %v", err)
	}

	run3ID, run3Status := sendTurn("e2e-ws-3-conflict", "edit and write app.go with stale version")
	if run3Status != store.RunStatusCompleted {
		t.Fatalf("Phase 3 conflict run status = %q, want completed", run3Status)
	}
	rawActs3, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run3ID+"/actions", nil, http.StatusOK)
	acts3 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs3)
	if len(acts3.Actions) != 2 {
		t.Fatalf("Phase 3 actions len = %d, want 2", len(acts3.Actions))
	}
	for i, a := range acts3.Actions {
		if a.State != store.ActionStateAccepted || !a.ResultIsError || a.ResultMetadata["error_code"] != "version_conflict" {
			t.Fatalf("Phase 3 action[%d] = %+v, want tool error_code=version_conflict", i, a)
		}
	}
	// Disk content MUST remain untouched external edit!
	stillExternal, err := os.ReadFile(filepath.Join(projDir, "app.go"))
	if err != nil || string(stillExternal) != externalAppGo {
		t.Fatalf("disk app.go after conflict = (%q, %v), want preserved external content %q", string(stillExternal), err, externalAppGo)
	}
	rawFCAfterConflict, _ := api.doJSON(t, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=app.go", nil, http.StatusOK)
	fcConflict := mustDecodeJSON[struct {
		Content string `json:"content"`
		Version string `json:"version"`
	}](t, rawFCAfterConflict)
	if fcConflict.Content != externalAppGo || fcConflict.Version != vExternal {
		t.Fatalf("HTTP /files/content after conflict = %+v, want external content & version", fcConflict)
	}

	// --- Phase 4: Trust & revoke-trust update rule-loading trust state without blocking file access (#148) ---
	api.doJSON(t, http.MethodPost, "/api/projects/"+proj.ID+"/workspace/trust", map[string]any{}, http.StatusOK)
	rawRevoked, _ := api.doJSON(t, http.MethodPost, "/api/projects/"+proj.ID+"/workspace/revoke-trust", map[string]any{}, http.StatusOK)
	revokedSt := mustDecodeJSON[struct {
		Trusted        bool   `json:"trusted"`
		BlockingReason string `json:"blocking_reason"`
	}](t, rawRevoked)
	if revokedSt.Trusted || revokedSt.BlockingReason != "" {
		t.Fatalf("Phase 4 revoked status = %+v, want trusted=false blocking_reason=\"\"", revokedSt)
	}

	api.doJSON(t, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=app.go", nil, http.StatusOK)

	run4ID, run4Status := sendTurn("e2e-ws-4-revoked", "read and edit after revoke-trust")
	if run4Status != store.RunStatusCompleted {
		t.Fatalf("Phase 4 revoked run status = %q, want completed", run4Status)
	}
	rawActs4, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+run4ID+"/actions", nil, http.StatusOK)
	acts4 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs4)
	if len(acts4.Actions) != 2 ||
		acts4.Actions[0].State != store.ActionStateAccepted || acts4.Actions[0].ResultIsError ||
		acts4.Actions[1].State != store.ActionStateAccepted || acts4.Actions[1].ResultIsError {
		t.Fatalf("Phase 4 revoked actions = %+v, want 2 successful ACCEPTED actions", acts4.Actions)
	}
	afterRevokeDisk, err := os.ReadFile(filepath.Join(projDir, "app.go"))
	if err != nil || string(afterRevokeDisk) != postRevokeApp {
		t.Fatalf("disk app.go after post-revoke edit = (%q, %v), want %q", string(afterRevokeDisk), err, postRevokeApp)
	}

	// --- Phase 5: Assert Layer 1 prefix byte-stability across EVERY single LLM call (#5 §3.2 #5) ---
	reqs := replay.Requests()
	if len(reqs) != 9 {
		t.Fatalf("observed %d LLM requests, want 9", len(reqs))
	}
	var baselineToolsJSON []byte
	for i, req := range reqs {
		if req.System != cli.DefaultLayer1SystemPrompt {
			t.Fatalf("LLM request[%d] System drifted from cli.DefaultLayer1SystemPrompt", i)
		}
		var names []string
		for _, td := range req.Tools {
			names = append(names, td.Name)
		}
		if !slices.Equal(names, []string{"edit", "read", "write"}) {
			t.Fatalf("LLM request[%d] tools = %v, want [edit read write]", i, names)
		}
		encoded, _ := json.Marshal(req.Tools)
		if i == 0 {
			baselineToolsJSON = encoded
		} else if !bytes.Equal(baselineToolsJSON, encoded) {
			t.Fatalf("LLM request[%d] tool schema JSON drifted from step 0", i)
		}
	}
}

// TestE2ERealServeWorkspaceAndDedicatedSessionNoFallback boots the real `eri serve` CLI entrypoint
// against a local httptest SSE provider stub to verify real CLI-to-HTTP wiring and Issue #5 §3.2 #3
// (narrowed by #148): when a session's dedicated worktree is missing on disk, both HTTP /files and
// relative-path tool calls fail explicitly without falling back to the project or scratch directory,
// while absolute host paths remain usable.
func TestE2ERealServeWorkspaceAndDedicatedSessionNoFallback(t *testing.T) {
	t.Parallel()

	outsideAbs := filepath.Join(t.TempDir(), "abs-readable.txt")
	if err := os.WriteFile(outsideAbs, []byte("absolute-still-works\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	absArgs, _ := json.Marshal(map[string]any{"path": outsideAbs})
	absArgsJSON, _ := json.Marshal(string(absArgs))

	var (
		mu   sync.Mutex
		turn int
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		turn++
		cur := turn
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if cur == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":["+
				"{\"index\":0,\"id\":\"call_ded_rel\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"origin.txt\\\"}\"}},"+
				"{\"index\":1,\"id\":\"call_ded_abs\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":"+string(absArgsJSON)+"}}"+
				"]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"dedicated-missing-reported\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	home := filepath.Join(t.TempDir(), "real-serve-ws-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("mock", testkit.ProviderCfg("Mock", model.WireAPIOpenAICompletions, mockLLM.URL+"/v1", testkit.ModelCfg("m1"))); err != nil {
		t.Fatal(err)
	}
	auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.SetCredential("mock", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "sk-e2e-real-serve"}); err != nil {
		t.Fatal(err)
	}

	serveCtx, cancelServe := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(serveCtx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()
	t.Cleanup(func() {
		cancelServe()
		if code := <-doneCh; code != 0 {
			t.Errorf("eri serve exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	})

	var ep core.ServerEndpoint
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var err error
		ep, err = core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ep.Addr == "" {
		t.Fatalf("eri serve did not publish server.json (stderr=%q)", stderr.String())
	}

	api := newE2EAPIClient("http://" + ep.Addr)

	projDir := t.TempDir()
	dedDir := filepath.Join(t.TempDir(), "dedicated-wt")
	if err := os.MkdirAll(dedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "origin.txt"), []byte("project-default\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dedDir, "origin.txt"), []byte("dedicated-worktree\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rawProj, _ := api.doJSON(t, http.MethodPost, "/api/projects", map[string]any{"name": "RealServeProj"}, http.StatusCreated)
	proj := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawProj)
	rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"project_id":   proj.ID,
		"title":        "DedicatedSess",
		"active_model": "mock/m1",
	}, http.StatusCreated)
	sess := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawSess)

	// Bind both project default dir and session dedicated dir.
	api.doJSON(t, http.MethodPut, "/api/projects/"+proj.ID+"/workspace", map[string]any{"root_path": projDir, "trusted": true}, http.StatusOK)
	api.doJSON(t, http.MethodPut, "/api/sessions/"+sess.ID+"/workspace", map[string]any{"root_path": dedDir, "trusted": true}, http.StatusOK)

	// Remove dedicated directory on disk -> HTTP /files and relative tool calls fail without falling back;
	// absolute paths still succeed and no scratch directory is created.
	if err := os.RemoveAll(dedDir); err != nil {
		t.Fatal(err)
	}

	rawErr, _ := api.doJSON(t, http.MethodGet, "/api/projects/"+proj.ID+"/files/content?path=origin.txt&session_id="+url.QueryEscape(sess.ID), nil, http.StatusUnprocessableEntity)
	if env := mustDecodeJSON[server.ErrorEnvelope](t, rawErr); env.Error.Code != server.ErrCodeDedicatedWorkspaceMissing {
		t.Fatalf("missing dedicated /files/content error = %+v, want dedicated_workspace_missing", env.Error)
	}

	rawSend, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", map[string]any{
		"idempotency_key": "real-serve-ded-missing",
		"text":            "read origin.txt and outside file",
	}, http.StatusAccepted)
	sent := mustDecodeJSON[struct {
		EventID string `json:"event_id"`
	}](t, rawSend)

	runID, status := waitE2ERunTerminal(t, api, sess.ID, sent.EventID)
	if status != store.RunStatusCompleted {
		t.Fatalf("run status = %q, want completed", status)
	}
	rawActs, _ := api.doJSON(t, http.MethodGet, "/api/runs/"+runID+"/actions", nil, http.StatusOK)
	acts := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs)
	if len(acts.Actions) != 2 {
		t.Fatalf("dedicated missing actions = %+v, want 2", acts.Actions)
	}
	relAct := acts.Actions[0]
	if relAct.State != store.ActionStateAccepted || !relAct.ResultIsError || !strings.Contains(relAct.ResultContent, "dedicated session workspace is missing") || strings.Contains(relAct.ResultContent, "project-default") {
		t.Fatalf("relative read with missing dedicated dir = %+v, want error without falling back to project-default", relAct)
	}
	absAct := acts.Actions[1]
	if absAct.State != store.ActionStateAccepted || absAct.ResultIsError || !strings.Contains(absAct.ResultContent, "absolute-still-works") {
		t.Fatalf("absolute read with missing dedicated dir = %+v, want success reading outsideAbs", absAct)
	}
	if _, err := os.Stat(filepath.Join(home, "scratch", sess.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory must not be created when dedicated binding is missing (stat err=%v)", err)
	}
}
