package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type writeTarget struct {
	name   string
	method string
	path   string
	body   string
}

func seedHardeningFixture(t *testing.T) (*Server, *core.Runtime, string, string) {
	t.Helper()
	ctx := context.Background()
	srv, rt := newTestServer(t)

	proj, err := rt.Store().CreateProject(ctx, store.Project{Name: "HardeningProj"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "HardeningSess"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg(
		"OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1",
		testkit.ModelCfg("gpt-5"),
	)); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	if err := rt.Auth().SetCredential("openai", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: "sk-hardening-secret-0123456789-abcd",
	}); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}
	return srv, rt, proj.ID, sess.ID
}

func allWriteTargets(projID, sessID string) []writeTarget {
	return []writeTarget{
		{"create project", http.MethodPost, "/api/projects", `{"name":"Injected"}`},
		{"patch project", http.MethodPatch, "/api/projects/" + projID, `{"name":"Injected"}`},
		{"delete project", http.MethodDelete, "/api/projects/" + projID, ""},
		{"create session", http.MethodPost, "/api/sessions", `{"title":"Injected"}`},
		{"patch session", http.MethodPatch, "/api/sessions/" + sessID, `{"version":1,"title":"Injected"}`},
		{"delete session", http.MethodDelete, "/api/sessions/" + sessID, ""},
		{"fork session", http.MethodPost, "/api/sessions/" + sessID + "/fork", `{"up_to_seq":0}`},
		{"set favorites", http.MethodPut, "/api/models/favorites", `{"favorites":[]}`},
		{"upsert provider", http.MethodPut, "/api/providers/openai", `{"wire_api":"openai-responses"}`},
		{"delete provider", http.MethodDelete, "/api/providers/openai", ""},
		{"upsert model", http.MethodPut, "/api/providers/openai/models/gpt-5", `{}`},
		{"delete model", http.MethodDelete, "/api/providers/openai/models/gpt-5", ""},
		{"set thinking map", http.MethodPut, "/api/providers/openai/models/gpt-5/thinking-map", `{"thinking_level_map":{"off":"none"}}`},
		{"discover models", http.MethodPost, "/api/providers/openai/discover", ""},
		{"upsert auth", http.MethodPut, "/api/auth/openai", `{"type":"bearer","token":"sk-new-secret-9876543210-wxyz"}`},
		{"delete auth", http.MethodDelete, "/api/auth/openai", ""},
	}
}

func serveWriteReq(h http.Handler, target writeTarget, host string, headers map[string][]string) *httptest.ResponseRecorder {
	var body io.Reader = http.NoBody
	if target.body != "" {
		body = strings.NewReader(target.body)
	}
	req := httptest.NewRequest(target.method, target.path, body)
	if host != "" {
		req.Host = host
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWriteProtectionCrossSiteAndContentTypeAcrossAllEndpoints(t *testing.T) {
	t.Parallel()

	srv, rt, projID, sessID := seedHardeningFixture(t)
	h := srv.Handler()
	targets := allWriteTargets(projID, sessID)

	modelsBefore, err := os.ReadFile(filepath.Join(rt.HomeDir(), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	authBefore, err := os.ReadFile(filepath.Join(rt.HomeDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("cross-site Sec-Fetch-Site and Origin rejected with 403 and watermark headers", func(t *testing.T) {
		badOrigins := []struct {
			name    string
			host    string
			headers map[string][]string
		}{
			{"sec-fetch-site cross-site", "127.0.0.1:8080", map[string][]string{"Sec-Fetch-Site": {"cross-site"}, "Content-Type": {"application/json"}}},
			{"sec-fetch-site same-site", "127.0.0.1:8080", map[string][]string{"Sec-Fetch-Site": {"same-site"}, "Content-Type": {"application/json"}}},
			{"sec-fetch-site unknown", "127.0.0.1:8080", map[string][]string{"Sec-Fetch-Site": {"weird"}, "Content-Type": {"application/json"}}},
			{"sec-fetch-site whitespace", "127.0.0.1:8080", map[string][]string{"Sec-Fetch-Site": {"   "}, "Content-Type": {"application/json"}}},
			{"duplicate sec-fetch-site", "127.0.0.1:8080", map[string][]string{"Sec-Fetch-Site": {"same-origin", "cross-site"}, "Content-Type": {"application/json"}}},
			{"origin host mismatch", "127.0.0.1:8080", map[string][]string{"Origin": {"https://evil.example"}, "Content-Type": {"application/json"}}},
			{"origin port mismatch", "127.0.0.1:8080", map[string][]string{"Origin": {"http://127.0.0.1:3000"}, "Content-Type": {"application/json"}}},
			{"origin null", "127.0.0.1:8080", map[string][]string{"Origin": {"null"}, "Content-Type": {"application/json"}}},
			{"origin malformed url", "127.0.0.1:8080", map[string][]string{"Origin": {"://bad"}, "Content-Type": {"application/json"}}},
			{"origin with path", "127.0.0.1:8080", map[string][]string{"Origin": {"http://127.0.0.1:8080/api"}, "Content-Type": {"application/json"}}},
			{"origin with userinfo", "127.0.0.1:8080", map[string][]string{"Origin": {"http://u@127.0.0.1:8080"}, "Content-Type": {"application/json"}}},
			{"origin non-http scheme", "127.0.0.1:8080", map[string][]string{"Origin": {"ftp://127.0.0.1:8080"}, "Content-Type": {"application/json"}}},
			{"duplicate origin", "127.0.0.1:8080", map[string][]string{"Origin": {"http://127.0.0.1:8080", "http://evil.example"}, "Content-Type": {"application/json"}}},
		}

		for _, tc := range badOrigins {
			for _, target := range targets {
				rec := serveWriteReq(h, target, tc.host, tc.headers)
				assertAPIError(t, rec, http.StatusForbidden, ErrCodeForbidden)
				assertSnapshotHeaders(t, rec)
			}
		}
	})

	t.Run("non-JSON Content-Type simple requests rejected with 415 and watermark headers", func(t *testing.T) {
		badContentTypes := []struct {
			name string
			vals []string
		}{
			{"text/plain", []string{"text/plain"}},
			{"text/plain with charset", []string{"text/plain; charset=utf-8"}},
			{"form urlencoded", []string{"application/x-www-form-urlencoded"}},
			{"multipart form-data", []string{"multipart/form-data; boundary=----eri"}},
			{"application/xml", []string{"application/xml"}},
			{"whitespace content-type", []string{"   "}},
			{"malformed content-type", []string{";;;"}},
			{"duplicate content-type", []string{"application/json", "text/plain"}},
		}

		for _, tc := range badContentTypes {
			for _, target := range targets {
				rec := serveWriteReq(h, target, "127.0.0.1:8080", map[string][]string{"Content-Type": tc.vals})
				assertAPIError(t, rec, http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType)
				assertSnapshotHeaders(t, rec)
			}
		}
	})

	t.Run("cross-site check precedes Content-Type check", func(t *testing.T) {
		rec := serveWriteReq(h, targets[0], "127.0.0.1:8080", map[string][]string{
			"Sec-Fetch-Site": {"cross-site"},
			"Content-Type":   {"text/plain"},
		})
		assertAPIError(t, rec, http.StatusForbidden, ErrCodeForbidden)
		assertSnapshotHeaders(t, rec)
	})

	// Verify none of the rejected requests above mutated SQLite, models.json, or auth.json.
	ctx := context.Background()
	prjs, err := rt.Store().ListProjects(ctx)
	if err != nil || len(prjs) != 1 || prjs[0].ID != projID || prjs[0].Name != "HardeningProj" {
		t.Fatalf("projects mutated by blocked requests: (%+v, %v)", prjs, err)
	}
	sessList, err := rt.Store().ListSessions(ctx, store.ListSessionsFilter{IncludeArchived: true})
	if err != nil || len(sessList) != 1 || sessList[0].ID != sessID || sessList[0].Title != "HardeningSess" {
		t.Fatalf("sessions mutated by blocked requests: (%+v, %v)", sessList, err)
	}
	modelsAfter, err := os.ReadFile(filepath.Join(rt.HomeDir(), "models.json"))
	if err != nil || string(modelsAfter) != string(modelsBefore) {
		t.Fatalf("models.json mutated by blocked requests")
	}
	authAfter, err := os.ReadFile(filepath.Join(rt.HomeDir(), "auth.json"))
	if err != nil || string(authAfter) != string(authBefore) {
		t.Fatalf("auth.json mutated by blocked requests")
	}
}

func TestWriteProtectionAllowsViteProxySameOriginCLIAndSafeMethods(t *testing.T) {
	t.Parallel()

	srv, rt, _, _ := seedHardeningFixture(t)
	h := srv.Handler()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
	}))
	defer upstream.Close()
	if err := rt.Models().UpsertProvider("localdisc", testkit.ProviderCfg("Local", model.WireAPIOpenAIResponses, upstream.URL+"/v1")); err != nil {
		t.Fatal(err)
	}

	// 1. Vite dev proxy (changeOrigin: true): Host=127.0.0.1:8080, Origin=http://localhost:5179, Sec-Fetch-Site=same-origin.
	viteRec := serveWriteReq(h, writeTarget{
		method: http.MethodPost, path: "/api/projects", body: `{"name":"ViteProxied"}`,
	}, "127.0.0.1:8080", map[string][]string{
		"Sec-Fetch-Site": {"same-origin"},
		"Origin":         {"http://localhost:5179"},
		"Content-Type":   {"Application/JSON; charset=utf-8"},
	})
	if viteRec.Code != http.StatusCreated {
		t.Fatalf("Vite proxy POST status = %d (body=%s), want 201", viteRec.Code, viteRec.Body.String())
	}

	// 2. Sec-Fetch-Site: none (browser direct/extension) succeeds.
	noneRec := serveWriteReq(h, writeTarget{
		method: http.MethodPost, path: "/api/projects", body: `{"name":"FetchNone"}`,
	}, "127.0.0.1:8080", map[string][]string{
		"Sec-Fetch-Site": {"none"},
		"Content-Type":   {"application/json"},
	})
	if noneRec.Code != http.StatusCreated {
		t.Fatalf("Sec-Fetch-Site:none POST status = %d (body=%s), want 201", noneRec.Code, noneRec.Body.String())
	}

	// 3. Same-origin without Sec-Fetch-Site (strict Origin host == r.Host, including IPv6) succeeds.
	originRec := serveWriteReq(h, writeTarget{
		method: http.MethodPost, path: "/api/projects", body: `{"name":"OriginMatch"}`,
	}, "[::1]:8080", map[string][]string{
		"Origin":       {"https://[::1]:8080"},
		"Content-Type": {"application/json"},
	})
	if originRec.Code != http.StatusCreated {
		t.Fatalf("same-origin IPv6 POST status = %d (body=%s), want 201", originRec.Code, originRec.Body.String())
	}
	var createdProj projectResponse
	if err := json.Unmarshal(originRec.Body.Bytes(), &createdProj); err != nil {
		t.Fatal(err)
	}

	// 4. Local CLI/test request without Origin/Sec-Fetch-Site and without Content-Type (bodyless POST/DELETE) succeeds.
	discRec := serveWriteReq(h, writeTarget{
		method: http.MethodPost, path: "/api/providers/localdisc/discover",
	}, "127.0.0.1:8080", nil)
	if discRec.Code != http.StatusOK {
		t.Fatalf("bodyless POST discover without Content-Type status = %d (body=%s), want 200", discRec.Code, discRec.Body.String())
	}
	delRec := serveWriteReq(h, writeTarget{
		method: http.MethodDelete, path: "/api/projects/" + createdProj.ID,
	}, "127.0.0.1:8080", nil)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("bodyless DELETE without Content-Type status = %d (body=%s), want 204", delRec.Code, delRec.Body.String())
	}

	// 5. Safe methods (GET / HEAD / OPTIONS) ignore cross-site and non-JSON headers.
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		req := httptest.NewRequest(method, "/api/capabilities", http.NoBody)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnsupportedMediaType {
			t.Fatalf("safe method %s unexpectedly blocked with %d", method, rec.Code)
		}
	}
}

func TestClosedRuntimeUniformGateWithExternalStoreAcrossAllAPI(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	extStore, err := store.Open(filepath.Join(t.TempDir(), "ext.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = extStore.Close() })

	rt, err := core.New(core.WithHome(t.TempDir()), core.WithStore(extStore))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	proj, err := extStore.CreateProject(ctx, store.Project{Name: "ExtProj"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := extStore.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "ExtSess"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg(
		"OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1",
		testkit.ModelCfg("gpt-5"),
	)); err != nil {
		t.Fatal(err)
	}
	if err := rt.Auth().SetCredential("openai", model.AuthCredential{
		Type:  model.AuthTypeBearer,
		Token: "sk-ext-store-canary-0123456789-abcd",
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(rt)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close(): %v", err)
	}

	// Every /api/* endpoint (reads, writes, capabilities, SSE, unknown paths) returns 503 runtime_closed.
	endpoints := append([]writeTarget{
		{"capabilities", http.MethodGet, "/api/capabilities", ""},
		{"list projects", http.MethodGet, "/api/projects", ""},
		{"get project", http.MethodGet, "/api/projects/" + proj.ID, ""},
		{"list sessions", http.MethodGet, "/api/sessions", ""},
		{"get session", http.MethodGet, "/api/sessions/" + sess.ID, ""},
		{"list messages", http.MethodGet, "/api/sessions/" + sess.ID + "/messages", ""},
		{"list models", http.MethodGet, "/api/models", ""},
		{"list providers", http.MethodGet, "/api/providers", ""},
		{"list auth", http.MethodGet, "/api/auth", ""},
		{"get auth", http.MethodGet, "/api/auth/openai", ""},
		{"events sse", http.MethodGet, "/api/events", ""},
		{"unknown api", http.MethodGet, "/api/unknown", ""},
	}, allWriteTargets(proj.ID, sess.ID)...)

	for _, ep := range endpoints {
		rec := serveWriteReq(h, ep, "127.0.0.1:8080", map[string][]string{"Content-Type": {"application/json"}})
		assertAPIError(t, rec, http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
		assertSnapshotHeaders(t, rec)
	}

	// External store must remain open and completely untouched by rejected requests.
	gotProj, err := extStore.GetProject(ctx, proj.ID)
	if err != nil || gotProj.Name != "ExtProj" {
		t.Fatalf("external store GetProject after rt.Close() = (%+v, %v)", gotProj, err)
	}
	gotSess, err := extStore.GetSession(ctx, sess.ID)
	if err != nil || gotSess.Title != "ExtSess" {
		t.Fatalf("external store GetSession after rt.Close() = (%+v, %v)", gotSess, err)
	}
	prjs, err := extStore.ListProjectsPage(ctx, store.PageParams{})
	if err != nil || len(prjs.Items) != 1 {
		t.Fatalf("external store ListProjectsPage after rt.Close() = (%+v, %v)", prjs, err)
	}
}

func TestPaginationMarkerFieldDetailsAndScopeValidation(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	prjA, err := rt.Store().CreateProject(ctx, store.Project{Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	prjB, err := rt.Store().CreateProject(ctx, store.Project{Name: "B"})
	if err != nil {
		t.Fatal(err)
	}
	sessA, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjA.ID, Title: "A"})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjB.ID, Title: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: sessA.ID, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("hi")},
	}); err != nil {
		t.Fatal(err)
	}

	badMarkerURLs := []string{
		"/api/projects?marker=prj_missing",
		"/api/sessions?marker=ses_missing",
		"/api/sessions?project_id=" + prjA.ID + "&marker=" + sessB.ID,
		"/api/sessions/" + sessA.ID + "/messages?marker=0",
		"/api/sessions/" + sessA.ID + "/messages?marker=-1",
		"/api/sessions/" + sessA.ID + "/messages?marker=01",
		"/api/sessions/" + sessA.ID + "/messages?marker=%2B1",
		"/api/sessions/" + sessA.ID + "/messages?marker=abc",
		"/api/sessions/" + sessA.ID + "/messages?marker=999",
	}
	for _, target := range badMarkerURLs {
		rec := doProjectReq(t, h, http.MethodGet, target, "")
		env := assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
		if field, _ := env.Error.Details["field"].(string); field != "marker" {
			t.Fatalf("GET %s details.field = %q, want \"marker\" (details=%v)", target, field, env.Error.Details)
		}
	}

	// Missing session still yields 404 not_found even when marker is passed.
	assertAPIError(t, doProjectReq(t, h, http.MethodGet, "/api/sessions/missing/messages?marker=bad", ""), http.StatusNotFound, ErrCodeNotFound)
}

func TestWriteProtectionRealHTTPWireRoundTrip(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	doWire := func(method, path, body, hostOverride string, headers map[string]string) (int, ErrorEnvelope) {
		t.Helper()
		var r io.Reader = http.NoBody
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(context.Background(), method, ts.URL+path, r)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if hostOverride != "" {
			req.Host = hostOverride
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("Client.Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.Header.Get(EventInstanceHeader) == "" || resp.Header.Get(SnapshotSeqHeader) == "" {
			t.Fatalf("missing snapshot watermark headers on %s %s: %+v", method, path, resp.Header)
		}
		var env ErrorEnvelope
		_ = json.NewDecoder(resp.Body).Decode(&env)
		return resp.StatusCode, env
	}

	// Browser simple request (text/plain with JSON payload + cross-site) blocked with 403.
	code403, env403 := doWire(http.MethodPost, "/api/projects", `{"name":"Evil"}`, "", map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Content-Type":   "text/plain",
	})
	if code403 != http.StatusForbidden || env403.Error.Code != ErrCodeForbidden {
		t.Fatalf("wire cross-site got (%d, %+v), want 403 forbidden", code403, env403.Error)
	}

	// Same-origin text/plain blocked with 415 unsupported_media_type.
	code415, env415 := doWire(http.MethodPost, "/api/projects", `{"name":"Plain"}`, "", map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"Content-Type":   "text/plain; charset=utf-8",
	})
	if code415 != http.StatusUnsupportedMediaType || env415.Error.Code != ErrCodeUnsupportedMediaType {
		t.Fatalf("wire text/plain got (%d, %+v), want 415 unsupported_media_type", code415, env415.Error)
	}

	// Vite dev proxy over real HTTP wire succeeds even when Origin != Host.
	codeOK, _ := doWire(http.MethodPost, "/api/projects", `{"name":"WireVite"}`, "127.0.0.1:8080", map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"Origin":         "http://localhost:5179",
		"Content-Type":   "application/json",
	})
	if codeOK != http.StatusCreated {
		t.Fatalf("wire Vite proxy got %d, want 201", codeOK)
	}

	prjs, err := rt.Store().ListProjects(context.Background())
	if err != nil || len(prjs) != 1 || prjs[0].Name != "WireVite" {
		t.Fatalf("persisted projects after wire checks = (%+v, %v), want [WireVite]", prjs, err)
	}
}
