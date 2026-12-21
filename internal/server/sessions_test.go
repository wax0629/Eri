package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func newSessionTestServer(t *testing.T, opts ...core.Option) (*Server, *core.Runtime, http.Handler) {
	t.Helper()
	allOpts := append([]core.Option{core.WithHome(t.TempDir())}, opts...)
	rt, err := core.New(allOpts...)
	if err != nil {
		t.Fatalf("core.New() error: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close() error: %v", err)
		}
	})
	srv, err := New(rt)
	if err != nil {
		t.Fatalf("server.New() error: %v", err)
	}
	return srv, rt, srv.Handler()
}

func doSessionRequest(handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	reqBody := http.NoBody
	var req *http.Request
	if body != "" || method == http.MethodPost || method == http.MethodPatch || method == http.MethodPut {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, target, reqBody)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeBodyJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response (%q) failed: %v", rec.Body.String(), err)
	}
	return out
}

func assertEmptyPageResponse(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("empty page status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("unmarshal empty page top-level (%q) failed: %v", rec.Body.String(), err)
	}
	rawItems, ok := top["items"]
	if !ok || strings.TrimSpace(string(rawItems)) != "[]" {
		t.Fatalf("expected top-level items to be [], got present=%v raw=%q (body=%s)", ok, string(rawItems), rec.Body.String())
	}
	if _, ok := top["next_marker"]; !ok {
		t.Fatalf("missing top-level next_marker in %s", rec.Body.String())
	}
	if _, ok := top["has_more"]; !ok {
		t.Fatalf("missing top-level has_more in %s", rec.Body.String())
	}
	page := decodeBodyJSON[PageResponse[json.RawMessage]](t, rec)
	if page.Items == nil || len(page.Items) != 0 || page.NextMarker != "" || page.HasMore {
		t.Fatalf("unexpected empty page contract: %+v (body=%s)", page, rec.Body.String())
	}
}

func seedTestModels(t *testing.T, rt *core.Runtime) {
	t.Helper()
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg(
		"OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1",
		testkit.ModelCfg("gpt-5"),
		testkit.ModelCfg("shared-model"),
	)); err != nil {
		t.Fatalf("UpsertProvider(openai): %v", err)
	}
	if err := rt.Models().UpsertProvider("anthropic", testkit.ProviderCfg(
		"Anthropic", model.WireAPIAnthropicMessages, "https://api.anthropic.com",
		testkit.ModelCfg("claude-sonnet-4-5"),
		testkit.ModelCfg("shared-model"),
	)); err != nil {
		t.Fatalf("UpsertProvider(anthropic): %v", err)
	}
}

func subscribeEvents(t *testing.T, rt *core.Runtime) *core.Subscription {
	t.Helper()
	sub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{BufferSize: 64})
	if err != nil {
		t.Fatalf("Events().Subscribe() error: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return sub
}

type testSessionEventData struct {
	Action          string     `json:"action"`
	SessionID       string     `json:"session_id"`
	ParentSessionID string     `json:"parent_session_id"`
	ProjectID       string     `json:"project_id"`
	ForkedUpToSeq   int64      `json:"forked_up_to_seq"`
	Title           string     `json:"title"`
	ActiveModel     string     `json:"active_model"`
	Paused          *bool      `json:"paused"`
	ArchivedAt      *time.Time `json:"archived_at"`
	Version         int64      `json:"version"`
	UpdatedAt       *time.Time `json:"updated_at"`
	SourceRunID     string     `json:"source_run_id"`
	SourceStepNo    *int       `json:"source_step_no"`
}

func readSessionEvent(t *testing.T, sub *core.Subscription) (core.Event, testSessionEventData) {
	t.Helper()
	select {
	case ev, ok := <-sub.Events():
		if !ok {
			t.Fatal("subscription closed before receiving event")
		}
		var data testSessionEventData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("unmarshal session event data (%s): %v", string(ev.Data), err)
		}
		return ev, data
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EventSessionUpdated")
		return core.Event{}, testSessionEventData{}
	}
}

func TestSessionCreateDefaultsAndValidation(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t, core.WithDefaultModel("claude-sonnet-4-5"))
	seedTestModels(t, rt)
	sub := subscribeEvents(t, rt)

	proj, err := rt.Store().CreateProject(context.Background(), store.Project{Name: "Eri"})
	if err != nil {
		t.Fatal(err)
	}

	// Default creation falls back to rt.DefaultModel() and emits EventSessionUpdated.
	rec := doSessionRequest(handler, http.MethodPost, "/api/sessions", `{}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/sessions {} status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(EventInstanceHeader) == "" || rec.Header().Get(SnapshotSeqHeader) == "" {
		t.Fatalf("missing snapshot watermark headers: inst=%q seq=%q", rec.Header().Get(EventInstanceHeader), rec.Header().Get(SnapshotSeqHeader))
	}
	defSess := decodeBodyJSON[sessionResponse](t, rec)
	if defSess.ID == "" || defSess.ActiveModel != "anthropic/claude-sonnet-4-5" || defSess.Version != 1 ||
		defSess.Paused || defSess.ArchivedAt != nil || string(defSess.Metadata) != "{}" {
		t.Fatalf("unexpected default session DTO: %+v", defSess)
	}
	ev, data := readSessionEvent(t, sub)
	if ev.Type != core.EventSessionUpdated || ev.SessionID != defSess.ID || data.Action != "created" || data.Version != 1 {
		t.Fatalf("unexpected created event: ev=%+v data=%+v", ev, data)
	}

	// Explicit creation with project_id, title, bare unique model normalization, and metadata.
	rec2 := doSessionRequest(handler, http.MethodPost, "/api/sessions",
		`{"project_id":"`+proj.ID+`","title":"Design Review","active_model":"gpt-5","metadata":{"env":"dev"}}`)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("POST /api/sessions explicit status = %d, want 201 (body=%s)", rec2.Code, rec2.Body.String())
	}
	explicit := decodeBodyJSON[sessionResponse](t, rec2)
	if explicit.ProjectID != proj.ID || explicit.Title != "Design Review" ||
		explicit.ActiveModel != "openai/gpt-5" || string(explicit.Metadata) != `{"env":"dev"}` {
		t.Fatalf("unexpected explicit session DTO: %+v", explicit)
	}
	_, _ = readSessionEvent(t, sub)

	// Error cases (table-driven).
	errCases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"empty body", "", http.StatusBadRequest, ErrCodeInvalidInput},
		{"top-level null", "null", http.StatusBadRequest, ErrCodeInvalidInput},
		{"top-level array", "[]", http.StatusBadRequest, ErrCodeInvalidInput},
		{"unknown field", `{"extra":true}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"whitespace active_model", `{"active_model":"   "}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"malformed active_model slash", `{"active_model":"openai/"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing model", `{"active_model":"openai/missing"}`, http.StatusNotFound, ErrCodeNotFound},
		{"ambiguous bare model", `{"active_model":"shared-model"}`, http.StatusConflict, ErrCodeConflict},
		{"nonexistent project_id", `{"project_id":"` + store.NewProjectID() + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"whitespace project_id", `{"project_id":"  "}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"inner-space project_id", `{"project_id":"prj 1"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null project_id", `{"project_id":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null title", `{"title":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null active_model", `{"active_model":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null metadata", `{"metadata":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"array metadata", `{"metadata":[1,2]}`, http.StatusBadRequest, ErrCodeInvalidInput},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			errRec := doSessionRequest(handler, http.MethodPost, "/api/sessions", tc.body)
			assertAPIError(t, errRec, tc.wantStatus, tc.wantCode)
		})
	}
	// Verify rejected create requests (including top-level null) did not persist extra sessions.
	listed, err := rt.Store().ListSessions(context.Background(), store.ListSessionsFilter{IncludeArchived: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 persisted sessions after rejected creates, got %d", len(listed))
	}
}

func TestSessionListGetDeleteAndPagination(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t)
	ctx := context.Background()
	sub := subscribeEvents(t, rt)

	// Empty list returns top-level non-null empty array and empty pagination metadata.
	emptyRec := doSessionRequest(handler, http.MethodGet, "/api/sessions", "")
	assertEmptyPageResponse(t, emptyRec)

	prjA, err := rt.Store().CreateProject(ctx, store.Project{Name: "Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	prjB, err := rt.Store().CreateProject(ctx, store.Project{Name: "Beta"})
	if err != nil {
		t.Fatal(err)
	}

	s1, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjA.ID, Title: "S1"})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjA.ID, Title: "S2"})
	if err != nil {
		t.Fatal(err)
	}
	s3, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjA.ID, Title: "S3"})
	if err != nil {
		t.Fatal(err)
	}
	archTime := time.Now().UTC()
	sArch, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjA.ID, Title: "Archived", ArchivedAt: &archTime})
	if err != nil {
		t.Fatal(err)
	}
	sOther, err := rt.Store().CreateSession(ctx, store.Session{ProjectID: prjB.ID, Title: "Beta"})
	if err != nil {
		t.Fatal(err)
	}
	// Touch s1 so updated_at order becomes [s1, s3, s2] for active prjA sessions.
	s1.Title = "S1 Touched"
	if s1, err = rt.Store().UpdateSession(ctx, s1); err != nil {
		t.Fatal(err)
	}

	// Cursor pagination filtered by project_id (default excludes archived).
	var gotIDs []string
	marker := ""
	for {
		target := "/api/sessions?project_id=" + prjA.ID + "&limit=2"
		if marker != "" {
			target += "&marker=" + marker
		}
		pageRec := doSessionRequest(handler, http.MethodGet, target, "")
		if pageRec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d (body=%s)", target, pageRec.Code, pageRec.Body.String())
		}
		page := decodeBodyJSON[PageResponse[sessionResponse]](t, pageRec)
		for _, item := range page.Items {
			gotIDs = append(gotIDs, item.ID)
		}
		if !page.HasMore {
			if page.NextMarker != "" {
				t.Fatalf("final page next_marker = %q, want empty", page.NextMarker)
			}
			break
		}
		marker = page.NextMarker
	}
	if want := []string{s1.ID, s3.ID, s2.ID}; !reflect.DeepEqual(gotIDs, want) {
		t.Fatalf("paginated prjA active IDs = %v, want %v", gotIDs, want)
	}

	// include_archived=true surfaces sArch.
	archRec := doSessionRequest(handler, http.MethodGet, "/api/sessions?project_id="+prjA.ID+"&include_archived=true", "")
	if archRec.Code != http.StatusOK {
		t.Fatalf("GET include_archived=true status = %d", archRec.Code)
	}
	archPage := decodeBodyJSON[PageResponse[sessionResponse]](t, archRec)
	if len(archPage.Items) != 4 {
		t.Fatalf("include_archived=true len = %d, want 4", len(archPage.Items))
	}
	foundArch := false
	for _, item := range archPage.Items {
		if item.ID == sArch.ID && item.ArchivedAt != nil {
			foundArch = true
		}
	}
	if !foundArch {
		t.Fatalf("archived session %s not returned with archived_at", sArch.ID)
	}

	// Invalid query parameters return 400 invalid_input.
	for _, badTarget := range []string{
		"/api/sessions?limit=0",
		"/api/sessions?limit=201",
		"/api/sessions?marker=unknown_id",
		"/api/sessions?include_archived=maybe",
		"/api/sessions?include_archived=",
		"/api/sessions?include_archived=true&include_archived=false",
		"/api/sessions?project_id=a&project_id=b",
		"/api/sessions?project_id=prj%201",
		"/api/sessions/ses%201",
		"/api/sessions?project_id=%20",
	} {
		badRec := doSessionRequest(handler, http.MethodGet, badTarget, "")
		assertAPIError(t, badRec, http.StatusBadRequest, ErrCodeInvalidInput)
	}

	// GET single session: hit and miss.
	getRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sOther.ID, "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/{id} status = %d", getRec.Code)
	}
	if got := decodeBodyJSON[sessionResponse](t, getRec); got.ID != sOther.ID || got.ProjectID != prjB.ID {
		t.Fatalf("GET /api/sessions/{id} = %+v", got)
	}
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/missing-session", ""), http.StatusNotFound, ErrCodeNotFound)

	// DELETE removes session, emits deleted event, preserves forked child, and returns 404 thereafter.
	child, err := rt.Store().ForkSession(ctx, store.ForkSessionParams{SourceSessionID: s1.ID, UpToSeq: 0})
	if err != nil {
		t.Fatal(err)
	}
	delRec := doSessionRequest(handler, http.MethodDelete, "/api/sessions/"+s1.ID, "")
	if delRec.Code != http.StatusNoContent || delRec.Body.Len() != 0 {
		t.Fatalf("DELETE status=%d body=%q, want 204 empty body", delRec.Code, delRec.Body.String())
	}
	ev, data := readSessionEvent(t, sub)
	if ev.Type != core.EventSessionUpdated || ev.SessionID != s1.ID || data.Action != "deleted" {
		t.Fatalf("unexpected delete event: ev=%+v data=%+v", ev, data)
	}
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/"+s1.ID, ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodDelete, "/api/sessions/"+s1.ID, ""), http.StatusNotFound, ErrCodeNotFound)

	childRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+child.ID, "")
	if childRec.Code != http.StatusOK {
		t.Fatalf("GET surviving child status = %d", childRec.Code)
	}
	if surviving := decodeBodyJSON[sessionResponse](t, childRec); surviving.ParentSessionID != "" {
		t.Fatalf("surviving child parent_session_id = %q, want empty", surviving.ParentSessionID)
	}
}

func TestSessionPatchOptimisticLockAndConcurrencyInvariant8(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t)
	seedTestModels(t, rt)
	sub := subscribeEvents(t, rt)
	ctx := context.Background()

	prj, err := rt.Store().CreateProject(ctx, store.Project{Name: "PatchProj"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := rt.Store().CreateSession(ctx, store.Session{
		ProjectID:   prj.ID,
		Title:       "Initial",
		ActiveModel: "anthropic/claude-sonnet-4-5",
		Paused:      true,
		Metadata:    json.RawMessage(`{"k":"v1"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Partial update of title only preserves project_id, active_model, paused, metadata and increments version.
	recV2 := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID, `{"version":1,"title":"Renamed"}`)
	if recV2.Code != http.StatusOK {
		t.Fatalf("PATCH v1->v2 status = %d (body=%s)", recV2.Code, recV2.Body.String())
	}
	v2 := decodeBodyJSON[sessionResponse](t, recV2)
	if v2.Version != 2 || v2.Title != "Renamed" || v2.ProjectID != prj.ID ||
		v2.ActiveModel != "anthropic/claude-sonnet-4-5" || !v2.Paused || string(v2.Metadata) != `{"k":"v1"}` {
		t.Fatalf("PATCH partial update altered untouched fields: %+v", v2)
	}
	ev, data := readSessionEvent(t, sub)
	if ev.Type != core.EventSessionUpdated || data.Action != "updated" || data.Version != 2 || data.Title != "Renamed" {
		t.Fatalf("unexpected patch event: ev=%+v data=%+v", ev, data)
	}

	// Switch model (with bare ref normalization) + archive + update metadata.
	recV3 := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID,
		`{"version":2,"active_model":"gpt-5","archived":true,"metadata":{"k":"v2"}}`)
	if recV3.Code != http.StatusOK {
		t.Fatalf("PATCH v2->v3 status = %d (body=%s)", recV3.Code, recV3.Body.String())
	}
	v3 := decodeBodyJSON[sessionResponse](t, recV3)
	if v3.Version != 3 || v3.ActiveModel != "openai/gpt-5" || v3.ArchivedAt == nil || string(v3.Metadata) != `{"k":"v2"}` {
		t.Fatalf("PATCH archive/model v3 mismatch: %+v", v3)
	}
	_, _ = readSessionEvent(t, sub)

	// Unarchive + unlink project_id (null) + clear active_model ("").
	recV4 := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID,
		`{"version":3,"archived":false,"project_id":null,"active_model":""}`)
	if recV4.Code != http.StatusOK {
		t.Fatalf("PATCH v3->v4 status = %d (body=%s)", recV4.Code, recV4.Body.String())
	}
	v4 := decodeBodyJSON[sessionResponse](t, recV4)
	if v4.Version != 4 || v4.ArchivedAt != nil || v4.ProjectID != "" || v4.ActiveModel != "" || v4.Title != "Renamed" {
		t.Fatalf("PATCH clear fields v4 mismatch: %+v", v4)
	}
	_, _ = readSessionEvent(t, sub)

	// Sequential stale version fails with 409 conflict without clobbering v4.
	staleRec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID, `{"version":2,"title":"StaleOverwrite"}`)
	assertAPIError(t, staleRec, http.StatusConflict, ErrCodeConflict)

	// Validation & error cases.
	badPatches := []struct {
		name       string
		path       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"missing version", "/api/sessions/" + sess.ID, `{"title":"X"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"zero version", "/api/sessions/" + sess.ID, `{"version":0,"title":"X"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"no mutable fields", "/api/sessions/" + sess.ID, `{"version":4}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null title", "/api/sessions/" + sess.ID, `{"version":4,"title":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"top-level null", "/api/sessions/" + sess.ID, "null", http.StatusBadRequest, ErrCodeInvalidInput},
		{"null active_model", "/api/sessions/" + sess.ID, `{"version":4,"active_model":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null archived", "/api/sessions/" + sess.ID, `{"version":4,"archived":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null metadata", "/api/sessions/" + sess.ID, `{"version":4,"metadata":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"array metadata stale version", "/api/sessions/" + sess.ID, `{"version":1,"metadata":[1,2]}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"array metadata missing session", "/api/sessions/does-not-exist", `{"version":1,"metadata":[1,2]}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"inner-space session_id", "/api/sessions/ses%201", `{"version":1,"title":"X"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"malformed model", "/api/sessions/" + sess.ID, `{"version":4,"active_model":"/gpt-5"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing model", "/api/sessions/" + sess.ID, `{"version":4,"active_model":"openai/nope"}`, http.StatusNotFound, ErrCodeNotFound},
		{"ambiguous model", "/api/sessions/" + sess.ID, `{"version":4,"active_model":"shared-model"}`, http.StatusConflict, ErrCodeConflict},
		{"missing project_id", "/api/sessions/" + sess.ID, `{"version":4,"project_id":"` + store.NewProjectID() + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing session", "/api/sessions/does-not-exist", `{"version":1,"title":"X"}`, http.StatusNotFound, ErrCodeNotFound},
	}
	for _, tc := range badPatches {
		t.Run(tc.name, func(t *testing.T) {
			errRec := doSessionRequest(handler, http.MethodPatch, tc.path, tc.body)
			assertAPIError(t, errRec, tc.wantStatus, tc.wantCode)
		})
	}
	assertAPIError(t, doSessionRequest(handler, http.MethodPut, "/api/sessions/"+sess.ID, `{}`), http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed)

	// Concurrent PATCH race on version 4 (12 goroutines -> exactly 1 wins 200, 11 get 409 conflict).
	const workers = 12
	var wins, conflicts atomic.Int32
	var winnerTitleMu sync.Mutex
	winnerTitle := ""
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			title := "RaceWinner-" + string(rune('A'+idx))
			raceRec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID,
				`{"version":4,"title":"`+title+`"}`)
			switch raceRec.Code {
			case http.StatusOK:
				wins.Add(1)
				winnerTitleMu.Lock()
				winnerTitle = title
				winnerTitleMu.Unlock()
			case http.StatusConflict:
				conflicts.Add(1)
				assertAPIError(t, raceRec, http.StatusConflict, ErrCodeConflict)
			default:
				t.Errorf("concurrent PATCH unexpected status=%d body=%s", raceRec.Code, raceRec.Body.String())
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("concurrent PATCH wins=%d conflicts=%d, want 1 win and %d conflicts", wins.Load(), conflicts.Load(), workers-1)
	}
	persisted, err := rt.Store().GetSession(ctx, sess.ID)
	if err != nil || persisted.Version != 5 || persisted.Title != winnerTitle {
		t.Fatalf("persisted after race = (%+v, %v), want version=5 title=%q", persisted, err, winnerTitle)
	}
}

func TestSessionMessagesPaginationAndUnknownCostInvariant6(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t)
	ctx := context.Background()

	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/missing/messages", ""), http.StatusNotFound, ErrCodeNotFound)

	sess, err := rt.Store().CreateSession(ctx, store.Session{Title: "History"})
	if err != nil {
		t.Fatal(err)
	}
	emptyRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/messages", "")
	assertEmptyPageResponse(t, emptyRec)

	run, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	exactCost := 0.0125
	zeroExactCost := 0.0
	if _, err := rt.Store().CommitRunStep(ctx, store.CommitRunStepParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		Messages: []store.StoredMessage{
			{
				StepNo: 0, Role: model.RoleUser,
				Content: []model.ContentBlock{testkit.TextBlock("inspect code")},
			},
			{
				StepNo: 1, Role: model.RoleAssistant,
				Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
				ThinkingLevel: model.ThinkingLevelMedium, StopReason: model.StopReasonToolUse,
				Content: []model.ContentBlock{
					testkit.ThinkingBlock("checking", "sig_1"),
					testkit.ToolUseBlock("call_1", "read", `{"path":"main.go"}`),
				},
				Usage: testkit.UsageWithCache(100, 50, 0, 20, 5),
				Cost:  model.Cost{Status: model.CostStatusUnknown}, // Must serialize cost_usd: null!
			},
			{
				StepNo: 1, Role: model.RoleToolResult,
				Content: []model.ContentBlock{testkit.ToolResultBlock("call_1", "read", "package main")},
			},
			{
				StepNo: 2, Role: model.RoleAssistant,
				Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
				StopReason: model.StopReasonStop,
				Content:    []model.ContentBlock{testkit.TextBlock("all clear")},
				Usage:      testkit.UsageNoCache(200, 40, 0),
				Cost:       model.Cost{CostUSD: &exactCost, Status: model.CostStatusExact},
			},
			{
				StepNo: 3, Role: model.RoleAssistant,
				Provider: spec.Provider, WireAPI: spec.WireAPI, Model: spec.Model,
				StopReason: model.StopReasonStop,
				Content:    []model.ContentBlock{testkit.TextBlock("free tier")},
				Usage:      testkit.UsageNoCache(10, 5, 0),
				Cost:       model.Cost{CostUSD: &zeroExactCost, Status: model.CostStatusExact},
			},
		},
		ToStatus:   store.RunStatusCompleted,
		StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	// Walk all 5 messages with limit=2 and verify strict seq ASC order.
	var collected []messageResponse
	marker := ""
	for {
		target := "/api/sessions/" + sess.ID + "/messages?limit=2"
		if marker != "" {
			target += "&marker=" + marker
		}
		rec := doSessionRequest(handler, http.MethodGet, target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d (body=%s)", target, rec.Code, rec.Body.String())
		}
		// Inspect raw JSON on page 1 to verify Issue #5 Invariant #6 (unknown cost_usd == null).
		if marker == "" {
			var rawPage struct {
				Items []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &rawPage); err != nil {
				t.Fatal(err)
			}
			costMap, ok := rawPage.Items[1]["cost"].(map[string]any)
			if !ok || costMap["status"] != "unknown" {
				t.Fatalf("msg[1] cost = %#v, want status=unknown", rawPage.Items[1]["cost"])
			}
			if val, exists := costMap["cost_usd"]; !exists || val != nil {
				t.Fatalf("msg[1] cost.cost_usd = (%#v, exists=%v), want explicit JSON null (not 0)", val, exists)
			}
		}

		page := decodeBodyJSON[PageResponse[messageResponse]](t, rec)
		collected = append(collected, page.Items...)
		if !page.HasMore {
			if page.NextMarker != "" {
				t.Fatalf("final page next_marker = %q, want empty", page.NextMarker)
			}
			break
		}
		marker = page.NextMarker
	}

	if len(collected) != 5 {
		t.Fatalf("collected %d messages, want 5", len(collected))
	}
	for i, msg := range collected {
		if msg.Seq != int64(i+1) {
			t.Fatalf("collected[%d].Seq = %d, want %d", i, msg.Seq, i+1)
		}
	}
	if collected[1].Content[0].Signature != "sig_1" || collected[1].Usage == nil || collected[1].Usage.CacheReadTokens != 50 {
		t.Fatalf("assistant provenance/usage lost: %+v", collected[1])
	}
	if collected[3].Cost.CostUSD == nil || *collected[3].Cost.CostUSD != exactCost || collected[3].Cost.Status != model.CostStatusExact {
		t.Fatalf("exact cost mismatch: %+v", collected[3].Cost)
	}
	if collected[4].Cost.CostUSD == nil || *collected[4].Cost.CostUSD != 0 || collected[4].Cost.Status != model.CostStatusExact {
		t.Fatalf("zero exact cost mismatch: %+v", collected[4].Cost)
	}

	// Invalid marker / limit return 400 invalid_input.
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/messages?marker=999", ""), http.StatusBadRequest, ErrCodeInvalidInput)
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/messages?limit=0", ""), http.StatusBadRequest, ErrCodeInvalidInput)
}

func TestSessionForkAndIncompleteStepContract(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t)
	seedTestModels(t, rt)
	sub := subscribeEvents(t, rt)
	ctx := context.Background()

	sess, err := rt.Store().CreateSession(ctx, store.Session{
		Title:       "Parent",
		ActiveModel: "anthropic/claude-sonnet-4-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherSess, err := rt.Store().CreateSession(ctx, store.Session{Title: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	run1, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	// Step 0 user prompt (seq 1).
	if _, err := rt.Store().CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run1.ID, ExpectedEpoch: run1.Epoch,
		Messages: []store.StoredMessage{{
			StepNo: 0, Role: model.RoleUser, Content: []model.ContentBlock{testkit.TextBlock("step0 prompt")},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// Step 1 assistant(tool_use) + pending action (seq 2) -> incomplete step!
	_, acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run1.ID, ExpectedEpoch: run1.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages,
			Model: "claude-sonnet-4-5", StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{testkit.ToolUseBlock("call_a", "tool_a", `{}`)},
		},
		Actions: []store.Action{{ToolUseID: "call_a", ToolName: "tool_a", ArgsJSON: []byte(`{}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// #89 resolution: incomplete step via (run_id, step_no) or explicit up_to_seq returns 409 conflict.
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
		`{"run_id":"`+run1.ID+`","step_no":1}`), http.StatusConflict, ErrCodeConflict)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
		`{"up_to_seq":2}`), http.StatusConflict, ErrCodeConflict)

	// Earlier complete step (step_no: 0 -> seq 1) succeeds even while step 1 is incomplete.
	recStep0 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
		`{"run_id":"`+run1.ID+`","step_no":0,"title":"Step0 Fork"}`)
	if recStep0.Code != http.StatusCreated {
		t.Fatalf("fork step0 status = %d (body=%s)", recStep0.Code, recStep0.Body.String())
	}
	fork0 := decodeBodyJSON[sessionResponse](t, recStep0)
	if fork0.ParentSessionID != sess.ID || fork0.ForkedUpToSeq != 1 || fork0.Title != "Step0 Fork" || fork0.ActiveModel != sess.ActiveModel {
		t.Fatalf("unexpected fork0 DTO: %+v", fork0)
	}
	ev0, data0 := readSessionEvent(t, sub)
	if ev0.Type != core.EventSessionUpdated || ev0.SessionID != fork0.ID || data0.Action != "forked" ||
		data0.ForkedUpToSeq != 1 || data0.SourceRunID != run1.ID || data0.SourceStepNo == nil || *data0.SourceStepNo != 0 {
		t.Fatalf("unexpected fork0 event: ev=%+v data=%+v", ev0, data0)
	}

	// Complete action and commit tool_result (seq 3).
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: run1.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: acts[0].ID, ExpectedEpoch: run1.Epoch, ToState: store.ActionStateAccepted, ResultContent: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	step1 := 1
	if _, err := rt.Store().CommitRunStep(ctx, store.CommitRunStepParams{
		RunID: run1.ID, ExpectedEpoch: run1.Epoch, StepNo: &step1,
		Messages: []store.StoredMessage{{
			StepNo: 1, Role: model.RoleToolResult,
			Content: []model.ContentBlock{testkit.ToolResultBlock("call_a", "tool_a", "ok")},
		}},
		ToStatus: store.RunStatusCompleted, StopReason: model.StopReasonStop,
	}); err != nil {
		t.Fatal(err)
	}

	// Now (run1, step_no=1) resolves to seq 3 and succeeds, while explicit up_to_seq=2 still splits pair -> 409 conflict!
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
		`{"up_to_seq":2}`), http.StatusConflict, ErrCodeConflict)

	recStep1 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
		`{"run_id":"`+run1.ID+`","step_no":1,"active_model":"gpt-5"}`)
	if recStep1.Code != http.StatusCreated {
		t.Fatalf("fork complete step1 status = %d (body=%s)", recStep1.Code, recStep1.Body.String())
	}
	fork1 := decodeBodyJSON[sessionResponse](t, recStep1)
	if fork1.ForkedUpToSeq != 3 || fork1.ActiveModel != "openai/gpt-5" {
		t.Fatalf("unexpected fork1 DTO: %+v", fork1)
	}
	_, _ = readSessionEvent(t, sub)

	// Verify forked child messages preserve seq 1..3 and cost_usd == null invariant.
	msgsRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+fork1.ID+"/messages", "")
	if msgsRec.Code != http.StatusOK {
		t.Fatalf("GET forked messages status = %d", msgsRec.Code)
	}
	msgsPage := decodeBodyJSON[PageResponse[messageResponse]](t, msgsRec)
	if len(msgsPage.Items) != 3 || msgsPage.Items[1].Cost.CostUSD != nil || msgsPage.Items[1].Cost.Status != model.CostStatusUnknown {
		t.Fatalf("fork1 messages mismatch: %+v", msgsPage.Items)
	}

	// Explicit positive up_to_seq=1 and up_to_seq=3 succeed with exact copied history,
	// and out-of-range up_to_seq=999 copies all available messages with ForkedUpToSeq preserved.
	for _, tc := range []struct {
		upToSeq  int64
		wantMsgs int
	}{
		{upToSeq: 1, wantMsgs: 1},
		{upToSeq: 3, wantMsgs: 3},
		{upToSeq: 999, wantMsgs: 3},
	} {
		recSeq := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
			`{"up_to_seq":`+strconv.FormatInt(tc.upToSeq, 10)+`}`)
		if recSeq.Code != http.StatusCreated {
			t.Fatalf("fork up_to_seq=%d status = %d (body=%s)", tc.upToSeq, recSeq.Code, recSeq.Body.String())
		}
		child := decodeBodyJSON[sessionResponse](t, recSeq)
		if child.ForkedUpToSeq != tc.upToSeq {
			t.Fatalf("fork up_to_seq=%d got ForkedUpToSeq=%d", tc.upToSeq, child.ForkedUpToSeq)
		}
		_, _ = readSessionEvent(t, sub)
		childMsgsRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+child.ID+"/messages", "")
		if childMsgsRec.Code != http.StatusOK {
			t.Fatalf("GET child messages status = %d", childMsgsRec.Code)
		}
		childMsgs := decodeBodyJSON[PageResponse[messageResponse]](t, childMsgsRec)
		if len(childMsgs.Items) != tc.wantMsgs {
			t.Fatalf("fork up_to_seq=%d copied %d messages, want %d", tc.upToSeq, len(childMsgs.Items), tc.wantMsgs)
		}
		for i, m := range childMsgs.Items {
			if m.Seq != int64(i+1) {
				t.Fatalf("fork up_to_seq=%d msg[%d].Seq = %d, want %d", tc.upToSeq, i, m.Seq, i+1)
			}
		}
	}

	// Explicit up_to_seq=0 forks empty history cleanly.
	recZero := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", `{"up_to_seq":0}`)
	if recZero.Code != http.StatusCreated {
		t.Fatalf("fork up_to_seq=0 status = %d (body=%s)", recZero.Code, recZero.Body.String())
	}
	if fz := decodeBodyJSON[sessionResponse](t, recZero); fz.ForkedUpToSeq != 0 {
		t.Fatalf("fork up_to_seq=0 DTO = %+v", fz)
	}
	_, _ = readSessionEvent(t, sub)

	// Invalid fork combinations & missing targets.
	forkErrCases := []struct {
		name       string
		sessionID  string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"empty json", sess.ID, `{}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"top-level null", sess.ID, `null`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"both run_id and up_to_seq", sess.ID, `{"run_id":"` + run1.ID + `","step_no":1,"up_to_seq":3}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"both run_id and up_to_seq zero", sess.ID, `{"run_id":"` + run1.ID + `","step_no":1,"up_to_seq":0}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"step_no without run_id", sess.ID, `{"step_no":0}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"run_id without step_no", sess.ID, `{"run_id":"` + run1.ID + `"}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"negative up_to_seq", sess.ID, `{"up_to_seq":-1}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"negative step_no", sess.ID, `{"run_id":"` + run1.ID + `","step_no":-1}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"whitespace run_id", sess.ID, `{"run_id":"  ","step_no":0}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"inner-space run_id", sess.ID, `{"run_id":"run 1","step_no":0}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null run_id", sess.ID, `{"up_to_seq":0,"run_id":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null title", sess.ID, `{"up_to_seq":0,"title":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null active_model", sess.ID, `{"up_to_seq":0,"active_model":null}`, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing active_model", sess.ID, `{"up_to_seq":0,"active_model":"openai/nope"}`, http.StatusNotFound, ErrCodeNotFound},
		{"ambiguous active_model", sess.ID, `{"up_to_seq":0,"active_model":"shared-model"}`, http.StatusConflict, ErrCodeConflict},
		{"missing source session", "missing-sess", `{"up_to_seq":0}`, http.StatusNotFound, ErrCodeNotFound},
		{"cross-session run_id", otherSess.ID, `{"run_id":"` + run1.ID + `","step_no":1}`, http.StatusNotFound, ErrCodeNotFound},
	}
	for _, tc := range forkErrCases {
		t.Run(tc.name, func(t *testing.T) {
			errRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+tc.sessionID+"/fork", tc.body)
			assertAPIError(t, errRec, tc.wantStatus, tc.wantCode)
		})
	}
}

func TestSessionEndpointsClosedRuntime(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t)
	sess, err := rt.Store().CreateSession(context.Background(), store.Session{Title: "WillClose"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close() error: %v", err)
	}

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/sessions", `{}`},
		{http.MethodGet, "/api/sessions", ""},
		{http.MethodGet, "/api/sessions/" + sess.ID, ""},
		{http.MethodPatch, "/api/sessions/" + sess.ID, `{"version":1,"title":"x"}`},
		{http.MethodDelete, "/api/sessions/" + sess.ID, ""},
		{http.MethodGet, "/api/sessions/" + sess.ID + "/messages", ""},
		{http.MethodPost, "/api/sessions/" + sess.ID + "/fork", `{"up_to_seq":0}`},
	}
	for _, tc := range cases {
		rec := doSessionRequest(handler, tc.method, tc.path, tc.body)
		assertAPIError(t, rec, http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	}
}

func TestSessionWritesSucceedWhenEventBusClosed(t *testing.T) {
	t.Parallel()

	bus := core.NewEventBus()
	_, rt, handler := newSessionTestServer(t, core.WithEventBus(bus))
	ctx := context.Background()
	if err := bus.Close(); err != nil {
		t.Fatalf("bus.Close() error: %v", err)
	}

	// Create commits to SQLite and returns 201 with the committed session even when EventBus is closed.
	createRec := doSessionRequest(handler, http.MethodPost, "/api/sessions", `{"title":"BusClosed"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/sessions with closed bus status = %d, want 201 (body=%s)", createRec.Code, createRec.Body.String())
	}
	created := decodeBodyJSON[sessionResponse](t, createRec)
	if created.ID == "" || created.Title != "BusClosed" {
		t.Fatalf("unexpected created session: %+v", created)
	}

	// Patch commits to SQLite and returns 200 with incremented version.
	patchRec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+created.ID, `{"version":1,"title":"Updated"}`)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/sessions with closed bus status = %d, want 200 (body=%s)", patchRec.Code, patchRec.Body.String())
	}
	patched := decodeBodyJSON[sessionResponse](t, patchRec)
	if patched.Version != 2 || patched.Title != "Updated" {
		t.Fatalf("unexpected patched session: %+v", patched)
	}

	// Fork commits child session to SQLite and returns 201 with the child session ID.
	forkRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+created.ID+"/fork", `{"up_to_seq":0,"title":"Forked"}`)
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("POST /fork with closed bus status = %d, want 201 (body=%s)", forkRec.Code, forkRec.Body.String())
	}
	forked := decodeBodyJSON[sessionResponse](t, forkRec)
	if forked.ID == "" || forked.ParentSessionID != created.ID || forked.Title != "Forked" {
		t.Fatalf("unexpected forked session: %+v", forked)
	}
	if _, err := rt.Store().GetSession(ctx, forked.ID); err != nil {
		t.Fatalf("forked child session not persisted: %v", err)
	}

	// Delete commits to SQLite and returns 204.
	delRec := doSessionRequest(handler, http.MethodDelete, "/api/sessions/"+created.ID, "")
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/sessions with closed bus status = %d, want 204 (body=%s)", delRec.Code, delRec.Body.String())
	}
	if _, err := rt.Store().GetSession(ctx, created.ID); err == nil {
		t.Fatalf("deleted session still exists in store")
	}
}

func TestSessionUpdatedEventPayloadClearsFieldsAndPreservesForkLink(t *testing.T) {
	t.Parallel()

	_, rt, handler := newSessionTestServer(t)
	seedTestModels(t, rt)
	ctx := context.Background()
	sub := subscribeEvents(t, rt)

	proj, err := rt.Store().CreateProject(ctx, store.Project{Name: "Tree"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := rt.Store().CreateSession(ctx, store.Session{
		ProjectID: proj.ID, Title: "Parent", ActiveModel: "openai/gpt-5", ThinkingLevel: model.ThinkingLevelHigh,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().AppendMessage(ctx, store.StoredMessage{
		SessionID: parent.ID, Role: model.RoleUser,
		Content: []model.ContentBlock{testkit.TextBlock("seed")},
	}); err != nil {
		t.Fatal(err)
	}

	// Fork child at up_to_seq=1, then archive it (version 1 -> 2), then clear all nullable/clearable fields (version 2 -> 3).
	forkRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+parent.ID+"/fork", `{"up_to_seq":1}`)
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("POST /fork status = %d (body=%s)", forkRec.Code, forkRec.Body.String())
	}
	child := decodeBodyJSON[sessionResponse](t, forkRec)
	_, _ = readSessionEvent(t, sub)

	archRec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+child.ID, `{"version":1,"archived":true}`)
	if archRec.Code != http.StatusOK {
		t.Fatalf("PATCH archive status = %d (body=%s)", archRec.Code, archRec.Body.String())
	}
	_, _ = readSessionEvent(t, sub)

	clearRec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+child.ID,
		`{"version":2,"archived":false,"project_id":null,"active_model":"","title":"","thinking_level":""}`)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("PATCH clear status = %d (body=%s)", clearRec.Code, clearRec.Body.String())
	}
	ev, _ := readSessionEvent(t, sub)

	var raw map[string]any
	if err := json.Unmarshal(ev.Data, &raw); err != nil {
		t.Fatalf("unmarshal raw event data (%s): %v", string(ev.Data), err)
	}
	if val, ok := raw["archived_at"]; !ok || val != nil {
		t.Fatalf("expected explicit archived_at:null in event payload, got ok=%v val=%#v (raw=%s)", ok, val, string(ev.Data))
	}
	for _, key := range []string{"project_id", "active_model", "title", "thinking_level"} {
		if val, ok := raw[key]; !ok || val != "" {
			t.Fatalf("expected explicit %s:\"\" in event payload, got ok=%v val=%#v (raw=%s)", key, ok, val, string(ev.Data))
		}
	}
	if raw["parent_session_id"] != parent.ID || raw["forked_up_to_seq"] != float64(1) || raw["version"] != float64(3) {
		t.Fatalf("expected preserved fork lineage & version in event payload: %s", string(ev.Data))
	}
	if updatedAt, ok := raw["updated_at"].(string); !ok || updatedAt == "" {
		t.Fatalf("expected non-empty updated_at in event payload: %s", string(ev.Data))
	}

	// Deleted event only contains action and session_id.
	delRec := doSessionRequest(handler, http.MethodDelete, "/api/sessions/"+child.ID, "")
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE child status = %d", delRec.Code)
	}
	delEv, _ := readSessionEvent(t, sub)
	var delRaw map[string]any
	if err := json.Unmarshal(delEv.Data, &delRaw); err != nil {
		t.Fatalf("unmarshal deleted event data: %v", err)
	}
	if len(delRaw) != 2 || delRaw["action"] != "deleted" || delRaw["session_id"] != child.ID {
		t.Fatalf("unexpected deleted event payload: %s", string(delEv.Data))
	}
}

func TestSessionEndpointsClosedRuntimeWithExternalStore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	extStore, err := store.Open(t.TempDir() + "/ext.db")
	if err != nil {
		t.Fatalf("store.Open() error: %v", err)
	}
	t.Cleanup(func() { _ = extStore.Close() })

	_, rt, handler := newSessionTestServer(t, core.WithStore(extStore))
	sess, err := extStore.CreateSession(ctx, store.Session{Title: "External"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close() error: %v", err)
	}
	if !rt.IsClosed() {
		t.Fatalf("expected rt.IsClosed() == true after Close")
	}

	// All 7 endpoints must return 503 runtime_closed even though external store stays open.
	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/sessions", `{"title":"ShouldNotWrite"}`},
		{http.MethodGet, "/api/sessions", ""},
		{http.MethodGet, "/api/sessions/" + sess.ID, ""},
		{http.MethodPatch, "/api/sessions/" + sess.ID, `{"version":1,"title":"Dirty"}`},
		{http.MethodDelete, "/api/sessions/" + sess.ID, ""},
		{http.MethodGet, "/api/sessions/" + sess.ID + "/messages", ""},
		{http.MethodPost, "/api/sessions/" + sess.ID + "/fork", `{"up_to_seq":0}`},
	}
	for _, tc := range cases {
		rec := doSessionRequest(handler, tc.method, tc.path, tc.body)
		assertAPIError(t, rec, http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	}

	// Verify external store was neither closed by rt.Close() nor mutated by rejected requests.
	got, err := extStore.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("external store GetSession after rt.Close() failed: %v", err)
	}
	if got.Title != "External" || got.Version != 1 {
		t.Fatalf("external store mutated after rt.Close(): %+v", got)
	}
	all, err := extStore.ListSessions(ctx, store.ListSessionsFilter{IncludeArchived: true})
	if err != nil || len(all) != 1 {
		t.Fatalf("expected exactly 1 untouched session in external store, got len=%d err=%v", len(all), err)
	}
}

func TestSessionAndRunThinkingLevelHTTPContract(t *testing.T) {
	t.Parallel()

	prov := &scriptedStreamProvider{
		stepFn: func(_ context.Context, _ int, _ *model.GenerateRequest) ([]model.StreamEvent, error) {
			return []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			}, nil
		},
	}
	_, rt, handler := newRunControlTestServer(t, prov)

	// Override openai/gpt-5 with reasoning tiers (off/low/medium/high, default medium).
	reasoningTrue := true
	reasoningFalse := false
	gpt5 := testkit.ModelCfg("gpt-5")
	gpt5.Reasoning = &reasoningTrue
	gpt5.DefaultThinking = model.ThinkingLevelMedium
	gpt5.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:    "none",
		model.ThinkingLevelLow:    "low",
		model.ThinkingLevelMedium: "medium",
		model.ThinkingLevelHigh:   "high",
	})
	plain := testkit.ModelCfg("plain-chat")
	plain.Reasoning = &reasoningFalse
	plain.DefaultThinking = model.ThinkingLevelOff
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg(
		"OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1", gpt5, plain,
	)); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	mustStartTestScheduler(t, rt)

	// 1. POST /api/sessions validation & persistence.
	for _, body := range []string{
		`{"thinking_level":null}`,
		`{"thinking_level":"turbo"}`,
		`{"thinking_level":" high "}`,
	} {
		rec := doSessionRequest(handler, http.MethodPost, "/api/sessions", body)
		assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
	}

	createRec := doSessionRequest(handler, http.MethodPost, "/api/sessions",
		`{"title":"Think","active_model":"openai/gpt-5","thinking_level":"high"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/sessions status = %d (body=%s)", createRec.Code, createRec.Body.String())
	}
	sess := decodeBodyJSON[sessionResponse](t, createRec)
	if sess.ThinkingLevel != model.ThinkingLevelHigh {
		t.Fatalf("created thinking_level = %q, want high", sess.ThinkingLevel)
	}

	// 2. PATCH /api/sessions/{id} supports updating only thinking_level, clearing it, and rejecting invalid values.
	for _, body := range []string{
		`{"version":1,"thinking_level":null}`,
		`{"version":1,"thinking_level":"extreme"}`,
	} {
		rec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID, body)
		assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
	}
	patchLowRec := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID,
		`{"version":1,"thinking_level":"low"}`)
	if patchLowRec.Code != http.StatusOK {
		t.Fatalf("PATCH thinking_level=low status = %d (body=%s)", patchLowRec.Code, patchLowRec.Body.String())
	}
	sess = decodeBodyJSON[sessionResponse](t, patchLowRec)
	if sess.ThinkingLevel != model.ThinkingLevelLow || sess.Version != 2 {
		t.Fatalf("patched session = %+v", sess)
	}

	// 3. POST /api/sessions/{id}/fork inherits, overrides, clears, and rejects invalid thinking_level.
	forkBad := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork",
		`{"up_to_seq":0,"thinking_level":"bad"}`)
	assertAPIError(t, forkBad, http.StatusBadRequest, ErrCodeInvalidInput)

	forkInheritRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", `{"up_to_seq":0}`)
	if forkInheritRec.Code != http.StatusCreated {
		t.Fatalf("POST /fork (inherit) status = %d, want 201 (body=%s)", forkInheritRec.Code, forkInheritRec.Body.String())
	}
	forkInherit := decodeBodyJSON[sessionResponse](t, forkInheritRec)
	if forkInherit.ID == "" || forkInherit.ID == sess.ID || forkInherit.ParentSessionID != sess.ID || forkInherit.ThinkingLevel != model.ThinkingLevelLow {
		t.Fatalf("fork inherit = %+v, want child of %s with thinking_level=low", forkInherit, sess.ID)
	}

	forkOverrideRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", `{"up_to_seq":0,"thinking_level":"max"}`)
	if forkOverrideRec.Code != http.StatusCreated {
		t.Fatalf("POST /fork (override) status = %d, want 201 (body=%s)", forkOverrideRec.Code, forkOverrideRec.Body.String())
	}
	forkOverride := decodeBodyJSON[sessionResponse](t, forkOverrideRec)
	if forkOverride.ID == "" || forkOverride.ID == sess.ID || forkOverride.ParentSessionID != sess.ID || forkOverride.ThinkingLevel != model.ThinkingLevelMax {
		t.Fatalf("fork override = %+v, want child of %s with thinking_level=max", forkOverride, sess.ID)
	}

	forkClearRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", `{"up_to_seq":0,"thinking_level":""}`)
	if forkClearRec.Code != http.StatusCreated {
		t.Fatalf("POST /fork (clear) status = %d, want 201 (body=%s)", forkClearRec.Code, forkClearRec.Body.String())
	}
	forkClear := decodeBodyJSON[sessionResponse](t, forkClearRec)
	if forkClear.ID == "" || forkClear.ID == sess.ID || forkClear.ParentSessionID != sess.ID || forkClear.ThinkingLevel != "" {
		t.Fatalf("fork clear = %+v, want child of %s with empty thinking_level", forkClear, sess.ID)
	}

	// 4. POST /messages and /steer validate thinking_level and pass valid overrides through to provider.
	for _, endpoint := range []string{"/messages", "/steer"} {
		for _, body := range []string{
			`{"text":"hi","thinking_level":null}`,
			`{"text":"hi","thinking_level":"bad"}`,
		} {
			rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+endpoint, body)
			assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
		}
	}

	// Run 1: no per-message override -> uses session low.
	rec1 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages",
		`{"idempotency_key":"http-think-1","text":"hello"}`)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("POST /messages status = %d (body=%s)", rec1.Code, rec1.Body.String())
	}
	waitForRunStatus(t, rt, sess.ID, 1, store.RunStatusCompleted)
	if got := prov.CallAt(0).ThinkingLevel; got != model.ThinkingLevelLow {
		t.Fatalf("run 1 provider thinking_level = %q, want low", got)
	}

	// Run 2: per-message override xhigh -> clamped to high (model ceiling).
	rec2 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages",
		`{"idempotency_key":"http-think-2","text":"hard task","thinking_level":"xhigh"}`)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("POST /messages(xhigh) status = %d (body=%s)", rec2.Code, rec2.Body.String())
	}
	waitForRunStatus(t, rt, sess.ID, 2, store.RunStatusCompleted)
	if got := prov.CallAt(1).ThinkingLevel; got != model.ThinkingLevelHigh {
		t.Fatalf("run 2 provider thinking_level = %q, want high (clamped from xhigh)", got)
	}

	// Run 3: clear session thinking_level -> falls back to model default (medium).
	patchClear := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID,
		`{"version":2,"thinking_level":""}`)
	if patchClear.Code != http.StatusOK {
		t.Fatalf("PATCH clear thinking_level status = %d (body=%s)", patchClear.Code, patchClear.Body.String())
	}
	rec3 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages",
		`{"idempotency_key":"http-think-3","text":"back to default"}`)
	if rec3.Code != http.StatusAccepted {
		t.Fatalf("POST /messages(default) status = %d", rec3.Code)
	}
	waitForRunStatus(t, rt, sess.ID, 3, store.RunStatusCompleted)
	if got := prov.CallAt(2).ThinkingLevel; got != model.ThinkingLevelMedium {
		t.Fatalf("run 3 provider thinking_level = %q, want medium (model default)", got)
	}

	// Run 4: non-reasoning model degrades explicit thinking_level to off cleanly.
	patchPlain := doSessionRequest(handler, http.MethodPatch, "/api/sessions/"+sess.ID,
		`{"version":3,"active_model":"openai/plain-chat","thinking_level":"high"}`)
	if patchPlain.Code != http.StatusOK {
		t.Fatalf("PATCH plain-chat status = %d (body=%s)", patchPlain.Code, patchPlain.Body.String())
	}
	rec4 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages",
		`{"idempotency_key":"http-think-4","text":"plain"}`)
	if rec4.Code != http.StatusAccepted {
		t.Fatalf("POST /messages(plain) status = %d", rec4.Code)
	}
	waitForRunStatus(t, rt, sess.ID, 4, store.RunStatusCompleted)
	if got := prov.CallAt(3).ThinkingLevel; got != model.ThinkingLevelOff {
		t.Fatalf("run 4 provider thinking_level = %q, want off for non-reasoning model", got)
	}
}

type serverLoopHookStub struct {
	beforeRunEnd func(context.Context, core.RunEndHookContext) (core.LoopDecision, error)
}

func (h serverLoopHookStub) BeforeStep(context.Context, core.StepHookContext) (core.LoopDecision, error) {
	return core.ProceedDecision(), nil
}

func (h serverLoopHookStub) BeforeRunEnd(ctx context.Context, info core.RunEndHookContext) (core.LoopDecision, error) {
	if h.beforeRunEnd != nil {
		return h.beforeRunEnd(ctx, info)
	}
	return core.ProceedDecision(), nil
}

type serverBlockingTool struct {
	started chan struct{}
	release chan struct{}
}

func (t *serverBlockingTool) Name() string                { return "wait_gate" }
func (t *serverBlockingTool) Description() string         { return "blocks until released" }
func (t *serverBlockingTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *serverBlockingTool) SideEffect() core.SideEffect { return core.SideEffectReadOnly }
func (t *serverBlockingTool) Execute(ctx context.Context, _ core.Call) (core.Result, error) {
	close(t.started)
	select {
	case <-t.release:
		return core.Result{Output: "gate released"}, nil
	case <-ctx.Done():
		return core.Result{}, ctx.Err()
	}
}

func TestSessionMessagesAndSSE_SyntheticUserMetadataConsistency(t *testing.T) {
	t.Parallel()

	gate := &serverBlockingTool{started: make(chan struct{}), release: make(chan struct{})}
	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	prov := model.NewReplayProvider([]model.ReplayTurn{
		{Events: []model.StreamEvent{
			{Type: model.StreamEventToolUseStart, ToolUseID: "call_gate", ToolName: "wait_gate"},
			{Type: model.StreamEventToolUseDelta, ToolUseID: "call_gate", Delta: `{}`},
			{Type: model.StreamEventToolUseEnd, ToolUseID: "call_gate"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "after steer"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "after completion check"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "after generic hook"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "truncated half"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonLength},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "completed second half"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
	})

	var hookCalls atomic.Int32
	hook := serverLoopHookStub{
		beforeRunEnd: func(_ context.Context, _ core.RunEndHookContext) (core.LoopDecision, error) {
			switch hookCalls.Add(1) {
			case 1:
				return core.ContinueWithPromptDecision("verify completion").WithSource(core.MessageSourceCompletionCheck), nil
			case 2:
				return core.ContinueWithPromptDecision("generic review"), nil
			default:
				return core.ProceedDecision(), nil
			}
		},
	}

	srv, rt, ts := newSSEServer(t,
		core.WithDefaultModel("anthropic/claude-sonnet-4-5"),
		core.WithModelSpec("anthropic/claude-sonnet-4-5", spec),
		core.WithProvider("anthropic", prov),
		core.WithTools(gate),
		core.WithLoopHooks(hook),
	)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	handler := srv.Handler()

	createRec := doSessionRequest(handler, http.MethodPost, "/api/sessions", `{"title":"synthetic-consistency"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/sessions status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	sess := decodeBodyJSON[sessionResponse](t, createRec)

	status, _, reader, closeStream := openSSEStream(t, ts.URL, "/api/events?session_id="+sess.ID, "")
	defer closeStream()
	if status != http.StatusOK {
		t.Fatalf("GET /api/events status = %d, want 200", status)
	}
	if _, err := reader.next(t); err != nil {
		t.Fatalf("initial SSE comment: %v", err)
	}

	sseDone := make(chan map[int64]json.RawMessage, 1)
	sseErr := make(chan error, 1)
	go func() {
		bySeq := make(map[int64]json.RawMessage)
		finishedRuns := 0
		for finishedRuns < 2 {
			_, ev, err := reader.nextEventErr()
			if err != nil {
				sseErr <- err
				return
			}
			switch ev.Type {
			case core.EventMessageAppended:
				var data core.MessageEventData
				if err := json.Unmarshal(ev.Data, &data); err != nil {
					sseErr <- err
					return
				}
				if data.Role == model.RoleUser {
					bySeq[data.Seq] = data.Metadata
				}
			case core.EventRunFinished:
				finishedRuns++
			}
		}
		sseDone <- bySeq
	}()

	send1 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages",
		`{"idempotency_key":"synth-run-1","text":"human initial"}`)
	if send1.Code != http.StatusAccepted {
		t.Fatalf("POST /messages run1 status=%d body=%s", send1.Code, send1.Body.String())
	}
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for gate tool execution")
	}

	steerRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/steer",
		`{"idempotency_key":"synth-steer-1","text":"human steer"}`)
	if steerRec.Code != http.StatusAccepted {
		t.Fatalf("POST /steer status=%d body=%s", steerRec.Code, steerRec.Body.String())
	}
	close(gate.release)
	waitForRunStatus(t, rt, sess.ID, 1, store.RunStatusCompleted)

	send2 := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages",
		`{"idempotency_key":"synth-run-2","text":"trigger length"}`)
	if send2.Code != http.StatusAccepted {
		t.Fatalf("POST /messages run2 status=%d body=%s", send2.Code, send2.Body.String())
	}
	waitForRunStatus(t, rt, sess.ID, 2, store.RunStatusCompleted)

	var sseMetaBySeq map[int64]json.RawMessage
	select {
	case err := <-sseErr:
		t.Fatalf("SSE reader error: %v", err)
	case sseMetaBySeq = <-sseDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSE run.finished frames")
	}

	listRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/messages?limit=50", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /messages status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	page := decodeBodyJSON[PageResponse[messageResponse]](t, listRec)
	var httpUsers []messageResponse
	for _, m := range page.Items {
		if m.Role == model.RoleUser {
			httpUsers = append(httpUsers, m)
		}
	}

	stored, err := rt.Store().ListMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	dbMetaBySeq := make(map[int64]json.RawMessage)
	for _, m := range stored {
		if m.Role == model.RoleUser {
			dbMetaBySeq[m.Seq] = m.Metadata
		}
	}

	wantSpecs := []struct {
		label      string
		wantSynth  bool
		wantSource string
	}{
		{label: "human_initial", wantSynth: false, wantSource: ""},
		{label: "human_steer", wantSynth: false, wantSource: ""},
		{label: "completion_check", wantSynth: true, wantSource: "completion_check"},
		{label: "generic_loop_hook", wantSynth: true, wantSource: "loop_hook"},
		{label: "human_run2", wantSynth: false, wantSource: ""},
		{label: "length_continue", wantSynth: true, wantSource: "length_continue"},
	}
	if len(httpUsers) != len(wantSpecs) {
		t.Fatalf("GET /messages user count = %d, want %d", len(httpUsers), len(wantSpecs))
	}

	for i, sp := range wantSpecs {
		msg := httpUsers[i]
		sources := map[string]json.RawMessage{
			"HTTP":   msg.Metadata,
			"SSE":    sseMetaBySeq[msg.Seq],
			"SQLite": dbMetaBySeq[msg.Seq],
		}
		for channel, raw := range sources {
			if len(raw) == 0 || string(raw) == "null" {
				t.Fatalf("%s %s seq=%d missing/null metadata: %q", channel, sp.label, msg.Seq, string(raw))
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("%s %s seq=%d invalid metadata JSON %q: %v", channel, sp.label, msg.Seq, string(raw), err)
			}
			syn, _ := decoded["synthetic"].(bool)
			src, _ := decoded["source"].(string)
			if syn != sp.wantSynth || src != sp.wantSource {
				t.Fatalf("%s %s seq=%d metadata=%s, want synthetic=%v source=%q",
					channel, sp.label, msg.Seq, string(raw), sp.wantSynth, sp.wantSource)
			}
			if !sp.wantSynth && string(raw) != "{}" {
				t.Fatalf("%s %s seq=%d metadata=%s, want {}", channel, sp.label, msg.Seq, string(raw))
			}
		}
	}
}
