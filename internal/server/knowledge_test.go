package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type knowledgeFixture struct {
	home    string
	rt      *core.Runtime
	st      *store.Store
	ws      *workspace.Manager
	know    *knowledge.Module
	handler http.Handler
}

func newKnowledgeFixture(t *testing.T, knownSecret string, turns ...model.ReplayTurn) *knowledgeFixture {
	return newKnowledgeFixtureWithProvider(t, knownSecret, model.NewReplayProvider(turns))
}

func newKnowledgeFixtureWithProvider(t *testing.T, knownSecret string, prov model.Provider) *knowledgeFixture {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws, _ := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
	eng, _ := ctxmod.NewEngine(ctxmod.Config{Store: st})
	var authPtr atomic.Pointer[model.AuthStore]
	know, err := knowledge.NewModule(knowledge.ModuleConfig{
		HomeDir: home, KnownSecrets: []string{knownSecret},
		KnownSecretsFunc: func() (out []string) {
			if auth := authPtr.Load(); auth != nil {
				for _, v := range auth.Views() {
					if res, e := auth.Resolve(v.Provider); e == nil && res.Secret != "" {
						out = append(out, res.Secret)
					}
				}
			}
			return out
		},
		WorkspaceDir: func(ctx context.Context, sid, pid string) (knowledge.WorkspaceDir, error) {
			var wsSt workspace.Status
			var wErr error
			if sid != "" {
				wsSt, wErr = ws.InspectSessionWorkspace(ctx, sid)
			} else if pid != "" {
				wsSt, wErr = ws.InspectProjectWorkspace(ctx, pid)
			}
			if wErr != nil || !wsSt.Bound || wsSt.Source == workspace.ScopeScratch {
				return knowledge.WorkspaceDir{}, wErr
			}
			return knowledge.WorkspaceDir{Dir: wsSt.RootPath, Bound: true, DirReady: wsSt.DirReady}, nil
		},
		SessionProject: func(ctx context.Context, sid string) (string, error) {
			s, e := st.GetSession(ctx, sid)
			return s.ProjectID, e
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := core.New(
		core.WithHome(home), core.WithStore(st), core.WithProvider("mock", prov),
		core.WithModelSpec("mock/m1", model.ModelSpec{Provider: "mock", Model: "m1", WireAPI: model.WireAPIOpenAICompletions, ContextWindow: 32000, MaxOutput: 4096}),
		core.WithDefaultModel("mock/m1"), core.WithPollInterval(5*time.Millisecond), workspace.ModuleOption(ws), knowledge.ModuleOption(know), ctxmod.ModuleOption(eng),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	authPtr.Store(rt.Auth())
	srv, _ := New(rt, WithWorkspace(ws), WithContext(eng), WithKnowledge(know))
	return &knowledgeFixture{home: home, rt: rt, st: st, ws: ws, know: know, handler: srv.Handler()}
}

func (f *knowledgeFixture) do(method, target, body string, headers ...[2]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader([]byte(body)))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, h := range headers {
		req.Header.Set(h[0], h[1])
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func decodeRec[T any](rec *httptest.ResponseRecorder) (out T) {
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func TestKnowledgeOptionValidationAndUnmounted404(t *testing.T) {
	t.Parallel()
	rt, _ := core.New(core.WithHome(t.TempDir()))
	t.Cleanup(func() { _ = rt.Close() })
	if _, err := New(rt, WithKnowledge(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("WithKnowledge(nil) err=%v", err)
	}
	srv, _ := New(rt)
	for _, tc := range [][2]string{
		{http.MethodGet, "/api/memory?scope=global"}, {http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md"},
		{http.MethodPut, "/api/memory/file"}, {http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md&expected_version=sha256:00"},
		{http.MethodGet, "/api/skills"},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc[0], tc[1], nil))
		if env := decodeRec[ErrorEnvelope](rec); rec.Code != http.StatusNotFound || env.Error.Code != ErrCodeNotFound {
			t.Errorf("%s %s status=%d code=%q", tc[0], tc[1], rec.Code, env.Error.Code)
		}
	}
}

func TestKnowledgeMemoryRESTAPI(t *testing.T) {
	t.Parallel()
	const literalSecret, dynSecret = "eri-server-literal-secret-2468135790", "eri-dynamic-http-secret-5566778899"
	f := newKnowledgeFixture(t, literalSecret)
	proj, _ := f.st.CreateProject(context.Background(), store.Project{Name: "P1"})

	rec := f.do(http.MethodPut, "/api/memory/file", `{"scope":"global","path":"MEMORY.md","content":"hello\nworld\n","create_only":true}`)
	put1 := decodeRec[putMemoryFileResponse](rec)
	if rec.Code != http.StatusOK || rec.Header().Get(SnapshotSeqHeader) == "" || !put1.Created || put1.Version == "" {
		t.Fatalf("create PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = os.WriteFile(filepath.Join(f.home, "memory", "global", "oversized.md"), bytes.Repeat([]byte("a"), int(knowledge.DefaultMaxMemoryFileBytes)+16), 0o600)
	if r := f.do(http.MethodGet, "/api/memory?scope=global", ""); r.Code != http.StatusOK || len(decodeRec[listMemoryResponse](r).Items) != 1 || decodeRec[listMemoryResponse](r).Items[0].Lines != 2 || !decodeRec[listMemoryResponse](r).Items[0].IsIndex {
		t.Fatalf("GET /api/memory status=%d body=%s", r.Code, r.Body.String())
	}
	if r := f.do(http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md", ""); r.Code != http.StatusOK || decodeRec[memoryFileResponse](r).Version != put1.Version || decodeRec[memoryFileResponse](r).Lines != 2 {
		t.Fatalf("GET /api/memory/file status=%d body=%s", r.Code, r.Body.String())
	}
	rec = f.do(http.MethodPut, "/api/memory/file", `{"scope":"global","path":"MEMORY.md","content":"draft\n","expected_version":"sha256:0000","save_conflict_draft":true}`)
	if env := decodeRec[ErrorEnvelope](rec); rec.Code != http.StatusConflict || env.Error.Code != ErrCodeConflict ||
		env.Error.Details["current_version"] != put1.Version || env.Error.Details["current_content"] != "hello\nworld\n" || !strings.HasPrefix(env.Error.Details["conflict_draft_path"].(string), "MEMORY.conflict-") {
		t.Fatalf("409 conflict draft mismatch: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if f.do(http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"`+dynSecret+`"}`).Code != http.StatusOK {
		t.Fatal("PUT /api/auth/openai failed")
	}
	for _, sec := range []string{literalSecret, dynSecret} {
		if r := f.do(http.MethodPut, "/api/memory/file", `{"scope":"global","path":"MEMORY.md","content":"k=`+sec+`","expected_version":"sha256:0000","save_conflict_draft":true}`); r.Code != http.StatusUnprocessableEntity || decodeRec[ErrorEnvelope](r).Error.Code != ErrCodeSecretDetected || decodeRec[ErrorEnvelope](r).Error.Details["rule"] != "known_secret" || strings.Contains(r.Body.String(), sec) {
			t.Fatalf("422 secret_detected mismatch: status=%d body=%s", r.Code, r.Body.String())
		}
	}
	for _, tc := range []struct {
		name, method, path, body string
		headers                  [][2]string
		wantStatus               int
		wantCode                 string
	}{
		{"missing_scope", http.MethodGet, "/api/memory", "", nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"global_with_project", http.MethodGet, "/api/memory?scope=global&project_id=" + proj.ID, "", nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"unknown_project", http.MethodGet, "/api/memory?scope=project&project_id=prj_missing", "", nil, http.StatusNotFound, ErrCodeNotFound},
		{"non_md_path", http.MethodGet, "/api/memory/file?scope=global&path=bad.txt", "", nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"unknown_field", http.MethodPut, "/api/memory/file", `{"scope":"global","path":"a.md","content":"x","extra":1}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null_content", http.MethodPut, "/api/memory/file", `{"scope":"global","path":"a.md","content":null}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"oversized_put", http.MethodPut, "/api/memory/file", `{"scope":"global","path":"big.md","content":"` + strings.Repeat("x", int(MaxJSONBodyBytes)+16) + `"}`, nil, http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge},
		{"cross_site_put", http.MethodPut, "/api/memory/file", `{"scope":"global","path":"a.md","content":"x"}`, [][2]string{{"Sec-Fetch-Site", "cross-site"}}, http.StatusForbidden, ErrCodeForbidden},
		{"bad_content_type", http.MethodPut, "/api/memory/file", `{}`, [][2]string{{"Content-Type", "text/plain"}}, http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType},
		{"delete_missing_ver", http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md", "", nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"delete_stale_ver", http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md&expected_version=sha256:0000", "", nil, http.StatusConflict, ErrCodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.do(tc.method, tc.path, tc.body, tc.headers...)
			if env := decodeRec[ErrorEnvelope](r); r.Code != tc.wantStatus || env.Error.Code != tc.wantCode {
				t.Fatalf("status=%d code=%q body=%s, want %d %s", r.Code, env.Error.Code, r.Body.String(), tc.wantStatus, tc.wantCode)
			}
		})
	}
	delQ := url.Values{"scope": {"global"}, "path": {"MEMORY.md"}, "expected_version": {put1.Version}}.Encode()
	if f.do(http.MethodDelete, "/api/memory/file?"+delQ, "").Code != http.StatusNoContent || f.do(http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md", "").Code != http.StatusNotFound {
		t.Fatal("DELETE or post-delete GET failed")
	}
}

func TestKnowledgeSkillsCompactAndInvalidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	summaryTurn := model.ReplayTurn{Events: []model.StreamEvent{
		{Type: model.StreamEventTextDelta, Delta: "## Goal\nCompacted summary.\n"},
		{Type: model.StreamEventDone, Usage: &model.Usage{UncachedInputTokens: 100, OutputTokens: 20}, StopReason: model.StopReasonStop},
	}}
	f := newKnowledgeFixture(t, "", summaryTurn, summaryTurn)
	proj, _ := f.st.CreateProject(ctx, store.Project{Name: "SkillProj"})
	sess, _ := f.st.CreateSession(ctx, store.Session{ProjectID: proj.ID, ActiveModel: "mock/m1"})
	sessDedicated, _ := f.st.CreateSession(ctx, store.Session{ProjectID: proj.ID, ActiveModel: "mock/m1"})
	wsDir, dedicatedDir := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte(strings.Repeat("rule line\n", 410)), 0o600)
	_ = os.WriteFile(filepath.Join(dedicatedDir, "AGENTS.md"), []byte("DEDICATED_RULES\n"), 0o600)
	wsSkill := filepath.Join(wsDir, ".agents", "skills", "demo", "SKILL.md")
	_ = os.MkdirAll(filepath.Dir(wsSkill), 0o755)
	_ = os.WriteFile(wsSkill, []byte("---\nname: demo\ndescription: Workspace demo\n---\n# Demo\n"), 0o600)
	_, _ = f.ws.BindSessionDir(ctx, sessDedicated.ID, dedicatedDir)
	if f.do(http.MethodPut, "/api/projects/"+proj.ID+"/workspace", `{"root_path":"`+wsDir+`"}`).Code != http.StatusOK {
		t.Fatal("PUT project workspace failed")
	}
	if rec := f.do(http.MethodGet, "/api/skills?session_id="+sess.ID, ""); rec.Code != http.StatusOK || len(decodeRec[listSkillsResponse](rec).Items) != 1 ||
		!decodeRec[listSkillsResponse](rec).AgentsMD.Truncated || decodeRec[listSkillsResponse](rec).AgentsMD.Lines != knowledge.MaxAgentsMDLines || decodeRec[listSkillsResponse](rec).AgentsMD.TotalLines != 410 {
		t.Fatalf("GET /api/skills status=%d body=%s", rec.Code, rec.Body.String())
	}
	if f.do(http.MethodGet, "/api/skills?session_id="+sess.ID+"&project_id="+proj.ID, "").Code != http.StatusBadRequest || f.do(http.MethodGet, "/api/skills?session_id=ses_missing", "").Code != http.StatusNotFound {
		t.Fatal("expected 400 on both ids and 404 on missing session")
	}

	// No-op /compact on empty session must not prematurely lock initial Layer 1 cache.
	emptySess, _ := f.st.CreateSession(ctx, store.Session{ActiveModel: "mock/m1"})
	wEmpty, _ := f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "EMPTY_V1\n"})
	if r := f.do(http.MethodPost, "/api/sessions/"+emptySess.ID+"/compact", `{}`); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"nothing_to_compact"`) {
		t.Fatalf("empty /compact status=%d body=%s", r.Code, r.Body.String())
	}
	wEmpty2, _ := f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "EMPTY_V2\n", ExpectedVersion: wEmpty.Version})
	if c, err := f.know.BuildContext(ctx, core.ContextHookInput{Session: emptySess}); err != nil || !strings.Contains(strings.Join(c.Layer1Segments, "\n"), "EMPTY_V2") {
		t.Fatalf("empty /compact prematurely locked V1: %+v err=%v", c, err)
	}

	// Project workspace rebind refreshes sessions inheriting project default but never invalidates dedicated-dir sessions.
	_, _ = f.know.BuildContext(ctx, core.ContextHookInput{Session: sess})
	_, _ = f.know.BuildContext(ctx, core.ContextHookInput{Session: sessDedicated})
	_ = os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("AGENTS_REBOUND_V2\n"), 0o600)
	wDed, _ := f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "AFTER_REBIND_V3\n", ExpectedVersion: wEmpty2.Version})
	_ = f.do(http.MethodPut, "/api/projects/"+proj.ID+"/workspace", `{"root_path":"`+wsDir+`"}`)
	if c, err := f.know.BuildContext(ctx, core.ContextHookInput{Session: sess}); err != nil || !strings.Contains(strings.Join(c.Layer1Segments, "\n"), "AGENTS_REBOUND_V2") {
		t.Fatalf("project workspace rebind did not refresh inheriting session: %+v err=%v", c, err)
	}
	if c, err := f.know.BuildContext(ctx, core.ContextHookInput{Session: sessDedicated}); err != nil || !strings.Contains(strings.Join(c.Layer1Segments, "\n"), "EMPTY_V2") {
		t.Fatalf("project workspace rebind spuriously invalidated dedicated session: %+v err=%v", c, err)
	}

	// Contrast identical-history manual /compact without vs with large MEMORY.md to verify Layer 1 token delta.
	seedHistory := func(sid string) {
		pad := strings.Repeat("compactable padding line 0123456789abcdef\n", 180)
		for range 4 {
			for _, role := range []model.Role{model.RoleUser, model.RoleAssistant} {
				_, _ = f.st.AppendMessage(ctx, store.StoredMessage{SessionID: sid, Role: role, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: pad}}})
			}
		}
	}
	sessBase, _ := f.st.CreateSession(ctx, store.Session{ActiveModel: "mock/m1"})
	seedHistory(sessBase.ID)
	seedHistory(sess.ID)
	wSmall, _ := f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "tiny\n", ExpectedVersion: wDed.Version})
	baseResp := decodeRec[compactSessionResponse](f.do(http.MethodPost, "/api/sessions/"+sessBase.ID+"/compact", `{}`))

	largeMem := "COMPACT_V1\n" + strings.Repeat("mem knowledge entry "+strings.Repeat("x", 90)+"\n", 180)
	wLarge, _ := f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: largeMem, ExpectedVersion: wSmall.Version})
	f.know.InvalidateSession(sess.ID)
	_, _ = f.know.BuildContext(ctx, core.ContextHookInput{Session: sess})
	_, _ = f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "COMPACT_V2\n", ExpectedVersion: wLarge.Version})
	rec := f.do(http.MethodPost, "/api/sessions/"+sess.ID+"/compact", `{}`)
	withResp := decodeRec[compactSessionResponse](rec)
	if rec.Code != http.StatusOK || !baseResp.Compacted || !withResp.Compacted || withResp.AfterTokens-baseResp.AfterTokens < 3000 {
		t.Fatalf("POST /compact Layer 1 delta too small: base=%+v with=%+v", baseResp, withResp)
	}
	if after, err := f.know.BuildContext(ctx, core.ContextHookInput{Session: sess}); err != nil || !strings.Contains(strings.Join(after.Layer1Segments, "\n"), "COMPACT_V2") {
		t.Fatalf("Layer 1 was not refreshed after POST /compact: %+v err=%v", after, err)
	}
	if f.do(http.MethodPatch, "/api/sessions/"+sess.ID, `{"version":1,"project_id":""}`).Code != http.StatusOK || f.do(http.MethodDelete, "/api/sessions/"+sess.ID, "").Code != http.StatusNoContent {
		t.Fatal("PATCH project_id or DELETE session failed")
	}
}

type barrierProvider struct{ entered, release chan struct{} }

func (p *barrierProvider) Name() string { return "mock" }

func (p *barrierProvider) Stream(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	close(p.entered)
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ch := make(chan model.StreamEvent, 2)
	ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "done"}
	ch <- model.StreamEvent{Type: model.StreamEventDone, Usage: &model.Usage{UncachedInputTokens: 50, OutputTokens: 10}, StopReason: model.StopReasonStop}
	close(ch)
	return ch, nil
}

func TestPatchSessionProjectBlockedDuringActiveRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bp := &barrierProvider{entered: make(chan struct{}), release: make(chan struct{})}
	f := newKnowledgeFixtureWithProvider(t, "", bp)
	if err := f.rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	projA, _ := f.st.CreateProject(ctx, store.Project{Name: "ProjA"})
	projB, _ := f.st.CreateProject(ctx, store.Project{Name: "ProjB"})
	sess, _ := f.st.CreateSession(ctx, store.Session{ProjectID: projA.ID, ActiveModel: "mock/m1"})
	if r := f.do(http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"k1","text":"hi"}`); r.Code != http.StatusAccepted {
		t.Fatalf("POST message status=%d body=%s", r.Code, r.Body.String())
	}
	select {
	case <-bp.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active run")
	}
	// Switching project_id while a run is active must fail with 409 conflict to prevent cross-project memory writes.
	if r := f.do(http.MethodPatch, "/api/sessions/"+sess.ID, `{"version":1,"project_id":"`+projB.ID+`"}`); r.Code != http.StatusConflict || decodeRec[ErrorEnvelope](r).Error.Code != ErrCodeConflict {
		t.Fatalf("PATCH project_id during active run status=%d body=%s, want 409 conflict", r.Code, r.Body.String())
	}
	close(bp.release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if active, _ := f.st.ListActiveRunsBySession(ctx, sess.ID); len(active) == 0 {
			if runs, _ := f.st.ListRuns(ctx, sess.ID); len(runs) > 0 && runs[0].Status == store.RunStatusCompleted {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if r := f.do(http.MethodPatch, "/api/sessions/"+sess.ID, `{"version":1,"project_id":"`+projB.ID+`"}`); r.Code != http.StatusOK {
		t.Fatalf("PATCH project_id after run completed status=%d body=%s", r.Code, r.Body.String())
	}
}
