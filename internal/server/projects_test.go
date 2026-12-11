package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

func doProjectReq(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" && (method == http.MethodGet || method == http.MethodDelete || method == http.MethodPut) {
		req = httptest.NewRequest(method, target, http.NoBody)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertSnapshotHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Header().Get(EventInstanceHeader) == "" {
		t.Fatalf("missing %s header", EventInstanceHeader)
	}
	if rec.Header().Get(SnapshotSeqHeader) == "" {
		t.Fatalf("missing %s header", SnapshotSeqHeader)
	}
}

func assertProjectDTOJSON(t *testing.T, raw []byte, wantName, wantRepo, wantMetaJSON string) projectResponse {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal project map (%q): %v", string(raw), err)
	}
	wantKeys := []string{"created_at", "id", "metadata", "name", "repo_ref", "updated_at"}
	gotKeys := make([]string, 0, len(obj))
	for k := range obj {
		gotKeys = append(gotKeys, k)
	}
	for _, wk := range wantKeys {
		if _, ok := obj[wk]; !ok {
			t.Fatalf("missing snake_case key %q in %v", wk, obj)
		}
	}
	if len(gotKeys) != len(wantKeys) {
		t.Fatalf("unexpected keys in project JSON: got %v, want %v", gotKeys, wantKeys)
	}
	if _, isMap := obj["metadata"].(map[string]any); !isMap {
		t.Fatalf("metadata = %T (%v), want JSON object", obj["metadata"], obj["metadata"])
	}

	var dto projectResponse
	if err := json.Unmarshal(raw, &dto); err != nil {
		t.Fatalf("unmarshal projectResponse: %v", err)
	}
	if !strings.HasPrefix(dto.ID, "prj_") || len(dto.ID) != 28 {
		t.Fatalf("id = %q, want prj_<24hex>", dto.ID)
	}
	if dto.Name != wantName || dto.RepoRef != wantRepo {
		t.Fatalf("got (name=%q, repo_ref=%q), want (%q, %q)", dto.Name, dto.RepoRef, wantName, wantRepo)
	}
	var gotMeta, wantMeta any
	if err := json.Unmarshal(dto.Metadata, &gotMeta); err != nil {
		t.Fatalf("invalid response metadata: %v", err)
	}
	if err := json.Unmarshal([]byte(wantMetaJSON), &wantMeta); err != nil {
		t.Fatalf("invalid wantMetaJSON: %v", err)
	}
	if !reflect.DeepEqual(gotMeta, wantMeta) {
		t.Fatalf("metadata = %s, want %s", string(dto.Metadata), wantMetaJSON)
	}
	if dto.CreatedAt.IsZero() || dto.UpdatedAt.IsZero() || dto.CreatedAt.Location() != time.UTC || dto.UpdatedAt.Location() != time.UTC {
		t.Fatalf("timestamps invalid or non-UTC: created=%v updated=%v", dto.CreatedAt, dto.UpdatedAt)
	}
	return dto
}

func TestProjectCRUDAndJSONContract(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	// Empty list serializes items as [] (not null).
	emptyRec := doProjectReq(t, h, http.MethodGet, "/api/projects", "")
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("GET /api/projects status = %d, want 200", emptyRec.Code)
	}
	assertSnapshotHeaders(t, emptyRec)
	if got := strings.TrimSpace(emptyRec.Body.String()); got != `{"items":[],"next_marker":"","has_more":false}` {
		t.Fatalf("empty list body = %s, want empty items array", got)
	}

	// Minimal POST defaults repo_ref="" and metadata={}; explicit empty id="" also auto-generates.
	createMin := doProjectReq(t, h, http.MethodPost, "/api/projects", `{"name":"Minimal"}`)
	if createMin.Code != http.StatusCreated {
		t.Fatalf("POST minimal status = %d, want 201 (body=%s)", createMin.Code, createMin.Body.String())
	}
	assertSnapshotHeaders(t, createMin)
	minProj := assertProjectDTOJSON(t, createMin.Body.Bytes(), "Minimal", "", `{}`)

	createEmptyID := doProjectReq(t, h, http.MethodPost, "/api/projects", `{"id":"","name":"AutoGen"}`)
	if createEmptyID.Code != http.StatusCreated {
		t.Fatalf("POST empty id status = %d, want 201 (body=%s)", createEmptyID.Code, createEmptyID.Body.String())
	}
	autoProj := assertProjectDTOJSON(t, createEmptyID.Body.Bytes(), "AutoGen", "", `{}`)
	if autoProj.ID == minProj.ID {
		t.Fatalf("expected distinct auto-generated IDs, got duplicate %q", autoProj.ID)
	}

	// Full POST with caller-supplied prj_ ID and duplicate ID -> 409 conflict.
	customID := store.NewProjectID()
	fullBody := `{"id":"` + customID + `","name":"Eri Core","repo_ref":"wax0629/Eri","metadata":{"lang":"go","tier":1}}`
	createFull := doProjectReq(t, h, http.MethodPost, "/api/projects", fullBody)
	if createFull.Code != http.StatusCreated {
		t.Fatalf("POST full status = %d, want 201 (body=%s)", createFull.Code, createFull.Body.String())
	}
	fullProj := assertProjectDTOJSON(t, createFull.Body.Bytes(), "Eri Core", "wax0629/Eri", `{"lang":"go","tier":1}`)
	if fullProj.ID != customID {
		t.Fatalf("id = %q, want %q", fullProj.ID, customID)
	}

	dupRec := doProjectReq(t, h, http.MethodPost, "/api/projects", `{"id":"`+customID+`","name":"Duplicate"}`)
	assertAPIError(t, dupRec, http.StatusConflict, ErrCodeConflict)

	// GET by ID returns persisted entity; missing returns 404.
	getRec := doProjectReq(t, h, http.MethodGet, "/api/projects/"+fullProj.ID, "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET single status = %d, want 200", getRec.Code)
	}
	assertProjectDTOJSON(t, getRec.Body.Bytes(), "Eri Core", "wax0629/Eri", `{"lang":"go","tier":1}`)
	assertAPIError(t, doProjectReq(t, h, http.MethodGet, "/api/projects/missing", ""), http.StatusNotFound, ErrCodeNotFound)

	// Linked session survives project deletion with project_id cleared via ON DELETE SET NULL.
	sess, err := rt.Store().CreateSession(context.Background(), store.Session{ProjectID: minProj.ID, Title: "Attached"})
	if err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	delRec := doProjectReq(t, h, http.MethodDelete, "/api/projects/"+minProj.ID, "")
	if delRec.Code != http.StatusNoContent || delRec.Body.Len() != 0 {
		t.Fatalf("DELETE status=%d body=%q, want 204 empty", delRec.Code, delRec.Body.String())
	}
	assertSnapshotHeaders(t, delRec)
	assertAPIError(t, doProjectReq(t, h, http.MethodGet, "/api/projects/"+minProj.ID, ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doProjectReq(t, h, http.MethodDelete, "/api/projects/"+minProj.ID, ""), http.StatusNotFound, ErrCodeNotFound)

	reloadedSess, err := rt.Store().GetSession(context.Background(), sess.ID)
	if err != nil || reloadedSess.ProjectID != "" {
		t.Fatalf("GetSession after project delete = (%+v, %v), want empty ProjectID", reloadedSess, err)
	}

	// Unsupported HTTP methods return JSON 405 with Allow header.
	rec405 := doProjectReq(t, h, http.MethodPut, "/api/projects/"+fullProj.ID, `{"name":"x"}`)
	if allow := rec405.Header().Get("Allow"); !strings.Contains(allow, http.MethodPatch) {
		t.Fatalf("Allow = %q, want PATCH", allow)
	}
	assertAPIError(t, rec405, http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed)
}

func TestProjectPartialPatchAndConcurrency(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	rec := doProjectReq(t, h, http.MethodPost, "/api/projects", `{"name":"Alpha","repo_ref":"org/alpha","metadata":{"a":1,"b":2}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed POST failed: %d %s", rec.Code, rec.Body.String())
	}
	proj := assertProjectDTOJSON(t, rec.Body.Bytes(), "Alpha", "org/alpha", `{"a":1,"b":2}`)

	// Pin timestamps in the past so PATCH assertions prove created_at stays fixed while updated_at advances.
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	pastStr := past.Format("2006-01-02T15:04:05.000000000Z")
	if _, err := rt.Store().DB().Exec(`UPDATE projects SET created_at = ?, updated_at = ? WHERE id = ?`, pastStr, pastStr, proj.ID); err != nil {
		t.Fatalf("pin project timestamps: %v", err)
	}

	// Sequential partial patches must never clobber omitted fields and must support explicit clearing.
	patchCases := []struct {
		name     string
		body     string
		wantName string
		wantRepo string
		wantMeta string
	}{
		{"update name only", `{"name":"Beta"}`, "Beta", "org/alpha", `{"a":1,"b":2}`},
		{"clear repo_ref only", `{"repo_ref":""}`, "Beta", "", `{"a":1,"b":2}`},
		{"set repo_ref only", `{"repo_ref":"org/beta"}`, "Beta", "org/beta", `{"a":1,"b":2}`},
		{"replace metadata only", `{"metadata":{"c":3}}`, "Beta", "org/beta", `{"c":3}`},
		{"clear metadata only", `{"metadata":{}}`, "Beta", "org/beta", `{}`},
	}

	for _, tc := range patchCases {
		r := doProjectReq(t, h, http.MethodPatch, "/api/projects/"+proj.ID, tc.body)
		if r.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", tc.name, r.Code, r.Body.String())
		}
		got := assertProjectDTOJSON(t, r.Body.Bytes(), tc.wantName, tc.wantRepo, tc.wantMeta)
		if !got.CreatedAt.Equal(past) {
			t.Fatalf("%s: created_at = %v, want preserved %v", tc.name, got.CreatedAt, past)
		}
		if !got.UpdatedAt.After(past) {
			t.Fatalf("%s: updated_at = %v, want after %v", tc.name, got.UpdatedAt, past)
		}
	}

	// Barrier-synchronized multi-round concurrent PATCHes updating 3 disjoint fields must all persist.
	for round := range 16 {
		wantName := fmt.Sprintf("Name_%d", round)
		wantRepo := fmt.Sprintf("org/repo_%d", round)
		wantMeta := fmt.Sprintf(`{"round":%d}`, round)
		bodies := []string{
			fmt.Sprintf(`{"name":%q}`, wantName),
			fmt.Sprintf(`{"repo_ref":%q}`, wantRepo),
			fmt.Sprintf(`{"metadata":%s}`, wantMeta),
		}

		start := make(chan struct{})
		errs := make(chan string, len(bodies))
		var wg sync.WaitGroup
		wg.Add(len(bodies))
		for _, body := range bodies {
			go func(payload string) {
				defer wg.Done()
				<-start
				r := doProjectReq(t, h, http.MethodPatch, "/api/projects/"+proj.ID, payload)
				if r.Code != http.StatusOK {
					errs <- fmt.Sprintf("round %d payload %s: status=%d body=%s", round, payload, r.Code, r.Body.String())
				}
			}(body)
		}
		close(start)
		wg.Wait()
		close(errs)
		for errMsg := range errs {
			t.Fatalf("concurrent PATCH failed: %s", errMsg)
		}

		finalRec := doProjectReq(t, h, http.MethodGet, "/api/projects/"+proj.ID, "")
		got := assertProjectDTOJSON(t, finalRec.Body.Bytes(), wantName, wantRepo, wantMeta)
		if !got.CreatedAt.Equal(past) {
			t.Fatalf("round %d: created_at = %v, want preserved %v", round, got.CreatedAt, past)
		}
	}

	// Barrier-synchronized concurrent PATCH vs DELETE must never resurrect a deleted project or return 500.
	for round := range 16 {
		seed := doProjectReq(t, h, http.MethodPost, "/api/projects", fmt.Sprintf(`{"name":"RaceDel_%d"}`, round))
		if seed.Code != http.StatusCreated {
			t.Fatalf("round %d seed POST failed: %d", round, seed.Code)
		}
		var target projectResponse
		if err := json.Unmarshal(seed.Body.Bytes(), &target); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var patchCode, delCode int
		var patchBody, delBody string
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			r := doProjectReq(t, h, http.MethodPatch, "/api/projects/"+target.ID, `{"name":"Ghost"}`)
			patchCode, patchBody = r.Code, r.Body.String()
		}()
		go func() {
			defer wg.Done()
			<-start
			r := doProjectReq(t, h, http.MethodDelete, "/api/projects/"+target.ID, "")
			delCode, delBody = r.Code, r.Body.String()
		}()
		close(start)
		wg.Wait()

		if delCode != http.StatusNoContent {
			t.Fatalf("round %d DELETE status = %d (body=%s), want 204", round, delCode, delBody)
		}
		if patchCode != http.StatusOK && patchCode != http.StatusNotFound {
			t.Fatalf("round %d PATCH status = %d (body=%s), want 200 or 404", round, patchCode, patchBody)
		}
		assertAPIError(t, doProjectReq(t, h, http.MethodGet, "/api/projects/"+target.ID, ""), http.StatusNotFound, ErrCodeNotFound)
	}
}

func TestProjectListCursorPagination(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	// Seed 5 projects, deliberately creating idB before idA so tied timestamps prove id ASC tie-breaking.
	idB := "prj_00000000000000000000000b"
	idA := "prj_00000000000000000000000a"
	seeds := []string{
		`{"name":"P0"}`,
		`{"id":"` + idB + `","name":"P_B"}`,
		`{"id":"` + idA + `","name":"P_A"}`,
		`{"name":"P3"}`,
		`{"name":"P4"}`,
	}
	var createdIDs []string
	for _, body := range seeds {
		r := doProjectReq(t, h, http.MethodPost, "/api/projects", body)
		if r.Code != http.StatusCreated {
			t.Fatalf("POST %s failed: %d %s", body, r.Code, r.Body.String())
		}
		var dto projectResponse
		if err := json.Unmarshal(r.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		createdIDs = append(createdIDs, dto.ID)
	}
	base := time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC)
	timestamps := []time.Duration{0, time.Second, time.Second, 2 * time.Second, 3 * time.Second}
	for i, id := range createdIDs {
		ts := base.Add(timestamps[i]).Format("2006-01-02T15:04:05.000000000Z")
		if _, err := rt.Store().DB().Exec(`UPDATE projects SET created_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatalf("set created_at[%d] failed: %v", i, err)
		}
	}
	wantIDs := []string{createdIDs[0], idA, idB, createdIDs[3], createdIDs[4]}

	var gotIDs []string
	marker, pages := "", 0
	for {
		target := "/api/projects?limit=2"
		if marker != "" {
			target += "&marker=" + marker
		}
		rec := doProjectReq(t, h, http.MethodGet, target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		var page PageResponse[projectResponse]
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("unmarshal page: %v", err)
		}
		for _, item := range page.Items {
			gotIDs = append(gotIDs, item.ID)
		}
		pages++
		if !page.HasMore {
			if page.NextMarker != "" {
				t.Fatalf("last page next_marker = %q, want empty", page.NextMarker)
			}
			break
		}
		marker = page.NextMarker
	}
	if pages != 3 || !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("paginated walk: pages=%d got=%v want=%v", pages, gotIDs, wantIDs)
	}

	for _, q := range []string{"?limit=0", "?limit=201", "?limit=bad", "?limit=1&limit=2", "?marker=prj_missing", "?marker=a&marker=b"} {
		assertAPIError(t, doProjectReq(t, h, http.MethodGet, "/api/projects"+q, ""), http.StatusBadRequest, ErrCodeInvalidInput)
	}
}

func TestProjectValidationErrorsAndClosedRuntime(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	h := srv.Handler()

	seed := doProjectReq(t, h, http.MethodPost, "/api/projects", `{"name":"Seed"}`)
	if seed.Code != http.StatusCreated {
		t.Fatalf("seed failed: %d", seed.Code)
	}
	var proj projectResponse
	if err := json.Unmarshal(seed.Body.Bytes(), &proj); err != nil {
		t.Fatal(err)
	}

	overLimit := `{"name":"` + strings.Repeat("a", int(MaxJSONBodyBytes)) + `"}`
	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{"post empty body", http.MethodPost, "/api/projects", "", http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"post null body", http.MethodPost, "/api/projects", "null", http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"post missing name", http.MethodPost, "/api/projects", `{"repo_ref":"a/b"}`, http.StatusBadRequest, ErrCodeInvalidInput, "name"},
		{"post blank name", http.MethodPost, "/api/projects", `{"name":"   "}`, http.StatusBadRequest, ErrCodeInvalidInput, "name"},
		{"post null name", http.MethodPost, "/api/projects", `{"name":null}`, http.StatusBadRequest, ErrCodeInvalidInput, "name"},
		{"post non-string name", http.MethodPost, "/api/projects", `{"name":123}`, http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"post trailing token", http.MethodPost, "/api/projects", `{"name":"Ok"} trailing`, http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"post invalid id", http.MethodPost, "/api/projects", `{"id":"bad","name":"Ok"}`, http.StatusBadRequest, ErrCodeInvalidInput, "id"},
		{"post uppercase hex id", http.MethodPost, "/api/projects", `{"id":"prj_00000000000000000000000A","name":"Ok"}`, http.StatusBadRequest, ErrCodeInvalidInput, "id"},
		{"post overlong hex id", http.MethodPost, "/api/projects", `{"id":"prj_019453c2a1b2c3d4e5f60708090a","name":"Ok"}`, http.StatusBadRequest, ErrCodeInvalidInput, "id"},
		{"post whitespace id", http.MethodPost, "/api/projects", `{"id":"   ","name":"Ok"}`, http.StatusBadRequest, ErrCodeInvalidInput, "id"},
		{"post null id", http.MethodPost, "/api/projects", `{"id":null,"name":"Ok"}`, http.StatusBadRequest, ErrCodeInvalidInput, "id"},
		{"post null repo_ref", http.MethodPost, "/api/projects", `{"name":"Ok","repo_ref":null}`, http.StatusBadRequest, ErrCodeInvalidInput, "repo_ref"},
		{"post array metadata", http.MethodPost, "/api/projects", `{"name":"Ok","metadata":[]}`, http.StatusBadRequest, ErrCodeInvalidInput, "metadata"},
		{"post null metadata", http.MethodPost, "/api/projects", `{"name":"Ok","metadata":null}`, http.StatusBadRequest, ErrCodeInvalidInput, "metadata"},
		{"post unknown field", http.MethodPost, "/api/projects", `{"name":"Ok","extra":1}`, http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"post over limit", http.MethodPost, "/api/projects", overLimit, http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge, ""},

		{"get blank id", http.MethodGet, "/api/projects/%20", "", http.StatusBadRequest, ErrCodeInvalidInput, "project_id"},
		{"delete blank id", http.MethodDelete, "/api/projects/%20", "", http.StatusBadRequest, ErrCodeInvalidInput, "project_id"},
		{"patch blank id", http.MethodPatch, "/api/projects/%20", `{"name":"Ok"}`, http.StatusBadRequest, ErrCodeInvalidInput, "project_id"},
		{"patch empty object", http.MethodPatch, "/api/projects/" + proj.ID, `{}`, http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"patch null body", http.MethodPatch, "/api/projects/" + proj.ID, `null`, http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"patch blank name", http.MethodPatch, "/api/projects/" + proj.ID, `{"name":"  "}`, http.StatusBadRequest, ErrCodeInvalidInput, "name"},
		{"patch null name", http.MethodPatch, "/api/projects/" + proj.ID, `{"name":null}`, http.StatusBadRequest, ErrCodeInvalidInput, "name"},
		{"patch null repo_ref", http.MethodPatch, "/api/projects/" + proj.ID, `{"repo_ref":null}`, http.StatusBadRequest, ErrCodeInvalidInput, "repo_ref"},
		{"patch null metadata", http.MethodPatch, "/api/projects/" + proj.ID, `{"metadata":null}`, http.StatusBadRequest, ErrCodeInvalidInput, "metadata"},
		{"patch array metadata", http.MethodPatch, "/api/projects/" + proj.ID, `{"metadata":[1]}`, http.StatusBadRequest, ErrCodeInvalidInput, "metadata"},
		{"patch unknown field", http.MethodPatch, "/api/projects/" + proj.ID, `{"extra":1}`, http.StatusBadRequest, ErrCodeInvalidInput, ""},
		{"patch missing project", http.MethodPatch, "/api/projects/missing", `{"name":"Ok"}`, http.StatusNotFound, ErrCodeNotFound, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := assertAPIError(t, doProjectReq(t, h, tc.method, tc.target, tc.body), tc.wantStatus, tc.wantCode)
			if tc.wantField != "" {
				if gotField, _ := env.Error.Details["field"].(string); gotField != tc.wantField {
					t.Fatalf("error.details.field = %q, want %q (details=%v)", gotField, tc.wantField, env.Error.Details)
				}
			}
		})
	}

	if err := rt.Close(); err != nil {
		t.Fatalf("rt.Close() error: %v", err)
	}
	assertAPIError(t, doProjectReq(t, h, http.MethodGet, "/api/projects", ""), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	assertAPIError(t, doProjectReq(t, h, http.MethodPost, "/api/projects", `{"name":"AfterClose"}`), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	assertAPIError(t, doProjectReq(t, h, http.MethodPatch, "/api/projects/"+proj.ID, `{"name":"AfterClose"}`), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	assertAPIError(t, doProjectReq(t, h, http.MethodDelete, "/api/projects/"+proj.ID, ""), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
}
