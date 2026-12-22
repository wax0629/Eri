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
	st      *store.Store
	ws      *workspace.Manager
	know    *knowledge.Module
	handler http.Handler
}

func newKnowledgeFixture(t *testing.T, knownSecret string, turns ...model.ReplayTurn) *knowledgeFixture {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
	if err != nil {
		t.Fatalf("workspace.NewManager: %v", err)
	}
	eng, err := ctxmod.NewEngine(ctxmod.Config{Store: st})
	if err != nil {
		t.Fatalf("context.NewEngine: %v", err)
	}
	know, err := knowledge.NewModule(knowledge.ModuleConfig{
		HomeDir: home, KnownSecrets: []string{knownSecret},
		WorkspaceDir: func(ctx context.Context, sid, pid string) (knowledge.WorkspaceDir, error) {
			var (
				wsSt workspace.Status
				wErr error
			)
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
			sess, sErr := st.GetSession(ctx, sid)
			return sess.ProjectID, sErr
		},
	})
	if err != nil {
		t.Fatalf("knowledge.NewModule: %v", err)
	}
	spec := model.ModelSpec{Provider: "mock", Model: "m1", WireAPI: model.WireAPIOpenAICompletions, ContextWindow: 32000, MaxOutput: 4096}
	rt, err := core.New(
		core.WithHome(home), core.WithStore(st), core.WithProvider("mock", model.NewReplayProvider(turns)),
		core.WithModelSpec("mock/m1", spec), core.WithDefaultModel("mock/m1"), core.WithPollInterval(5*time.Millisecond),
		workspace.ModuleOption(ws), knowledge.ModuleOption(know), ctxmod.ModuleOption(eng),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	srv, err := New(rt, WithWorkspace(ws), WithContext(eng), WithKnowledge(know))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return &knowledgeFixture{st: st, ws: ws, know: know, handler: srv.Handler()}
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

func TestKnowledgeOptionValidationAndUnmounted404(t *testing.T) {
	t.Parallel()
	rt, err := core.New(core.WithHome(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if _, err := New(rt, WithKnowledge(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("WithKnowledge(nil) err=%v, want ErrInvalidConfig", err)
	}
	srv, _ := New(rt)
	for _, tc := range [][2]string{
		{http.MethodGet, "/api/memory?scope=global"},
		{http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md"},
		{http.MethodPut, "/api/memory/file"},
		{http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md&expected_version=sha256:00"},
		{http.MethodGet, "/api/skills"},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc[0], tc[1], nil))
		var env ErrorEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if rec.Code != http.StatusNotFound || env.Error.Code != ErrCodeNotFound {
			t.Errorf("%s %s status=%d code=%q, want 404 not_found", tc[0], tc[1], rec.Code, env.Error.Code)
		}
	}
}

func TestKnowledgeMemoryRESTAPI(t *testing.T) {
	t.Parallel()
	const literalSecret = "eri-server-literal-secret-2468135790"
	f := newKnowledgeFixture(t, literalSecret)
	proj, _ := f.st.CreateProject(context.Background(), store.Project{Name: "P1"})

	rec := f.do(http.MethodPut, "/api/memory/file", `{"scope":"global","path":"MEMORY.md","content":"hello\nworld\n","create_only":true}`)
	var put1 putMemoryFileResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &put1)
	if rec.Code != http.StatusOK || rec.Header().Get(SnapshotSeqHeader) == "" || !put1.Created || put1.Version == "" {
		t.Fatalf("create PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = f.do(http.MethodGet, "/api/memory?scope=global", "")
	var listed listMemoryResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &listed)
	if rec.Code != http.StatusOK || len(listed.Items) != 1 || !listed.Items[0].IsIndex || listed.Items[0].Lines != 2 {
		t.Fatalf("GET /api/memory status=%d resp=%+v", rec.Code, listed)
	}
	rec = f.do(http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md", "")
	var got memoryFileResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got.Content != "hello\nworld\n" || got.Version != put1.Version || got.Lines != 2 {
		t.Fatalf("GET /api/memory/file status=%d resp=%+v", rec.Code, got)
	}
	rec = f.do(http.MethodPut, "/api/memory/file", `{"scope":"global","path":"MEMORY.md","content":"draft\n","expected_version":"sha256:0000","save_conflict_draft":true}`)
	var confEnv ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &confEnv)
	if draftRel, _ := confEnv.Error.Details["conflict_draft_path"].(string); rec.Code != http.StatusConflict || confEnv.Error.Code != ErrCodeConflict ||
		confEnv.Error.Details["current_version"] != put1.Version || confEnv.Error.Details["current_content"] != "hello\nworld\n" || !strings.HasPrefix(draftRel, "MEMORY.conflict-") {
		t.Fatalf("409 conflict draft mismatch: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = f.do(http.MethodPut, "/api/memory/file", `{"scope":"global","path":"MEMORY.md","content":"k=`+literalSecret+`","expected_version":"sha256:0000","save_conflict_draft":true}`)
	var secEnv ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &secEnv)
	if rec.Code != http.StatusUnprocessableEntity || secEnv.Error.Code != ErrCodeSecretDetected ||
		secEnv.Error.Details["rule"] != "known_secret" || strings.Contains(rec.Body.String(), literalSecret) {
		t.Fatalf("422 secret_detected mismatch: status=%d body=%s", rec.Code, rec.Body.String())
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
		{"cross_site_put", http.MethodPut, "/api/memory/file", `{"scope":"global","path":"a.md","content":"x"}`, [][2]string{{"Sec-Fetch-Site", "cross-site"}}, http.StatusForbidden, ErrCodeForbidden},
		{"bad_content_type", http.MethodPut, "/api/memory/file", `{}`, [][2]string{{"Content-Type", "text/plain"}}, http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType},
		{"delete_missing_ver", http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md", "", nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"delete_stale_ver", http.MethodDelete, "/api/memory/file?scope=global&path=MEMORY.md&expected_version=sha256:0000", "", nil, http.StatusConflict, ErrCodeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.do(tc.method, tc.path, tc.body, tc.headers...)
			var env ErrorEnvelope
			_ = json.Unmarshal(r.Body.Bytes(), &env)
			if r.Code != tc.wantStatus || env.Error.Code != tc.wantCode {
				t.Fatalf("status=%d code=%q body=%s, want %d %s", r.Code, env.Error.Code, r.Body.String(), tc.wantStatus, tc.wantCode)
			}
		})
	}
	delQ := url.Values{"scope": {"global"}, "path": {"MEMORY.md"}, "expected_version": {put1.Version}}.Encode()
	if rec = f.do(http.MethodDelete, "/api/memory/file?"+delQ, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = f.do(http.MethodGet, "/api/memory/file?scope=global&path=MEMORY.md", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET deleted file status=%d, want 404", rec.Code)
	}
}

func TestKnowledgeSkillsAndCompactInvalidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newKnowledgeFixture(t, "", model.ReplayTurn{
		Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "## Goal\nCompacted summary.\n"},
			{Type: model.StreamEventDone, Usage: &model.Usage{UncachedInputTokens: 100, OutputTokens: 20}, StopReason: model.StopReasonStop},
		},
	})
	proj, _ := f.st.CreateProject(ctx, store.Project{Name: "SkillProj"})
	sess, _ := f.st.CreateSession(ctx, store.Session{ProjectID: proj.ID, ActiveModel: "mock/m1"})
	wsDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte(strings.Repeat("rule line\n", 410)), 0o600)
	wsSkill := filepath.Join(wsDir, ".agents", "skills", "demo", "SKILL.md")
	_ = os.MkdirAll(filepath.Dir(wsSkill), 0o755)
	_ = os.WriteFile(wsSkill, []byte("---\nname: demo\ndescription: Workspace demo\n---\n# Demo\n"), 0o600)
	_, _ = f.ws.BindSessionDir(ctx, sess.ID, wsDir)

	rec := f.do(http.MethodGet, "/api/skills?session_id="+sess.ID, "")
	var sk listSkillsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sk)
	if rec.Code != http.StatusOK || len(sk.Items) != 1 || sk.Items[0].Source != "workspace" ||
		!sk.AgentsMD.Loaded || !sk.AgentsMD.Truncated || sk.AgentsMD.Lines != knowledge.MaxAgentsMDLines || sk.AgentsMD.TotalLines != 410 {
		t.Fatalf("GET /api/skills status=%d resp=%+v", rec.Code, sk)
	}
	if rec = f.do(http.MethodGet, "/api/skills?session_id="+sess.ID+"&project_id="+proj.ID, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("both session_id and project_id status=%d, want 400", rec.Code)
	}
	if rec = f.do(http.MethodGet, "/api/skills?session_id=ses_missing", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing session_id status=%d, want 404", rec.Code)
	}

	w1, _ := f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "COMPACT_V1\n"})
	_, _ = f.know.BuildContext(ctx, core.ContextHookInput{Session: sess})
	_, _ = f.know.Memory().Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "COMPACT_V2\n", ExpectedVersion: w1.Version})
	pad := strings.Repeat("compactable padding line 0123456789abcdef\n", 180)
	for range 4 {
		_, _ = f.st.AppendMessage(ctx, store.StoredMessage{SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: pad}}})
		_, _ = f.st.AppendMessage(ctx, store.StoredMessage{SessionID: sess.ID, Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: pad}}})
	}
	if rec = f.do(http.MethodPost, "/api/sessions/"+sess.ID+"/compact", `{}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"compacted":true`) {
		t.Fatalf("POST /compact status=%d body=%s", rec.Code, rec.Body.String())
	}
	if after, err := f.know.BuildContext(ctx, core.ContextHookInput{Session: sess}); err != nil || !strings.Contains(strings.Join(after.Layer1Segments, "\n"), "COMPACT_V2") {
		t.Fatalf("Layer 1 was not refreshed after POST /compact: %+v err=%v", after, err)
	}
}
