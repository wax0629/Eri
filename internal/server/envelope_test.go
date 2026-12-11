package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func assertAPIError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) ErrorEnvelope {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeJSON {
		t.Fatalf("Content-Type = %q, want %q", ct, contentTypeJSON)
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal ErrorEnvelope failed (%q): %v", rec.Body.String(), err)
	}
	if env.Error.Code != wantCode || env.Error.Message == "" {
		t.Fatalf("error = %+v, want code=%q with non-empty message", env.Error, wantCode)
	}
	return env
}

func newTestServer(t *testing.T) (*Server, *core.Runtime) {
	t.Helper()
	rt, err := core.New(core.WithHome(t.TempDir()))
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
	return srv, rt
}

func TestWriteAPIErrorDomainMapping(t *testing.T) {
	t.Parallel()
	wrap := func(err error) error { return fmt.Errorf("context: %w", err) }

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"store.ErrInvalidInput", wrap(store.ErrInvalidInput), http.StatusBadRequest, ErrCodeInvalidInput},
		{"model.ErrInvalidModelConfig", wrap(model.ErrInvalidModelConfig), http.StatusBadRequest, ErrCodeInvalidInput},
		{"model.ErrInvalidCredential", wrap(model.ErrInvalidCredential), http.StatusBadRequest, ErrCodeInvalidInput},
		{"model.ErrInvalidEnvPlaceholder", wrap(model.ErrInvalidEnvPlaceholder), http.StatusBadRequest, ErrCodeInvalidInput},
		{"model.ErrDiscoveryInvalidInput", &model.DiscoveryError{Kind: model.DiscoveryErrorInvalidInput}, http.StatusBadRequest, ErrCodeInvalidInput},
		{"core.ErrInvalidConfig", wrap(core.ErrInvalidConfig), http.StatusBadRequest, ErrCodeInvalidInput},
		{"core.ErrModelRequired", wrap(core.ErrModelRequired), http.StatusBadRequest, ErrCodeInvalidInput},
		{"core.ErrUnsupportedWireAPI", wrap(core.ErrUnsupportedWireAPI), http.StatusBadRequest, ErrCodeInvalidInput},
		{"core.ErrInvalidEventType", wrap(core.ErrInvalidEventType), http.StatusBadRequest, ErrCodeInvalidInput},
		{"core.ErrInvalidEventPayload", wrap(core.ErrInvalidEventPayload), http.StatusBadRequest, ErrCodeInvalidInput},

		{"store.ErrNotFound", wrap(store.ErrNotFound), http.StatusNotFound, ErrCodeNotFound},
		{"model.ErrProviderNotFound", wrap(model.ErrProviderNotFound), http.StatusNotFound, ErrCodeNotFound},
		{"model.ErrModelNotFound", wrap(model.ErrModelNotFound), http.StatusNotFound, ErrCodeNotFound},
		{"model.ErrAuthNotFound", wrap(model.ErrAuthNotFound), http.StatusNotFound, ErrCodeNotFound},
		{"model.ErrDiscoveryNotFound", &model.DiscoveryError{Kind: model.DiscoveryErrorNotFound, StatusCode: 404}, http.StatusNotFound, ErrCodeNotFound},

		{"store.ErrStaleEpoch precedes ErrConflict", wrap(store.ErrStaleEpoch), http.StatusConflict, ErrCodeStaleEpoch},
		{"store.ErrInvalidTransition", wrap(store.ErrInvalidTransition), http.StatusConflict, ErrCodeInvalidTransition},
		{"store.ErrConflict", wrap(store.ErrConflict), http.StatusConflict, ErrCodeConflict},
		{"model.ErrAmbiguousModel", wrap(model.ErrAmbiguousModel), http.StatusConflict, ErrCodeConflict},
		{"model.ErrProviderModified", wrap(model.ErrProviderModified), http.StatusConflict, ErrCodeConflict},

		{"model.ErrAuthNotConfigured", wrap(model.ErrAuthNotConfigured), http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured},
		{"model.ErrMissingEnvVar", wrap(model.ErrMissingEnvVar), http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured},
		{"DiscoveryErrorAuth wrapping ErrMissingEnvVar", &model.DiscoveryError{Kind: model.DiscoveryErrorAuth, Err: model.ErrMissingEnvVar}, http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured},

		{"model.ErrDiscoveryRateLimited", &model.DiscoveryError{Kind: model.DiscoveryErrorRateLimited, StatusCode: 429}, http.StatusTooManyRequests, ErrCodeRateLimited},

		{"model.ErrDiscoveryAuth upstream 401", &model.DiscoveryError{Kind: model.DiscoveryErrorAuth, StatusCode: 401}, http.StatusBadGateway, ErrCodeUpstreamError},
		{"model.ErrDiscoveryUpstream", &model.DiscoveryError{Kind: model.DiscoveryErrorUpstream, StatusCode: 500}, http.StatusBadGateway, ErrCodeUpstreamError},
		{"model.ErrDiscoveryNetwork", &model.DiscoveryError{Kind: model.DiscoveryErrorNetwork, Err: io.ErrUnexpectedEOF}, http.StatusBadGateway, ErrCodeUpstreamError},
		{"model.ErrDiscoveryInvalidResponse", &model.DiscoveryError{Kind: model.DiscoveryErrorInvalidResponse, StatusCode: 200}, http.StatusBadGateway, ErrCodeUpstreamError},

		{"core.ErrRuntimeClosed", wrap(core.ErrRuntimeClosed), http.StatusServiceUnavailable, ErrCodeRuntimeClosed},
		{"core.ErrEventBusClosed", wrap(core.ErrEventBusClosed), http.StatusServiceUnavailable, ErrCodeRuntimeClosed},
		{"store.ErrClosed", wrap(store.ErrClosed), http.StatusServiceUnavailable, ErrCodeRuntimeClosed},

		{"unknown error", errors.New("sqlite internal stack trace"), http.StatusInternalServerError, ErrCodeInternalError},
		{"nil error", nil, http.StatusInternalServerError, ErrCodeInternalError},
		{"explicit APIError", newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "bad field", map[string]any{"field": "name"}), http.StatusBadRequest, ErrCodeInvalidInput},
		{"zero-value APIError", &APIError{}, http.StatusInternalServerError, ErrCodeInternalError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			writeAPIError(rec, tc.err)
			assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
		})
	}
}

func TestWriteAPIErrorRedactsSecretsAndInternalDetails(t *testing.T) {
	t.Parallel()
	const secret = "sk-live-super-secret-token-9876543210"
	errs := []error{
		fmt.Errorf("db failure with %s at /home/user/.eri/auth.json", secret),
		fmt.Errorf("%w: %s", model.ErrInvalidCredential, secret),
		fmt.Errorf("%w: %s", model.ErrInvalidEnvPlaceholder, secret),
		&model.DiscoveryError{Kind: model.DiscoveryErrorAuth, StatusCode: 401, Message: "rejected " + secret},
	}

	for i, err := range errs {
		rec := httptest.NewRecorder()
		writeAPIError(rec, err)
		if body := rec.Body.String(); strings.Contains(body, secret) || strings.Contains(body, "/home/user") {
			t.Fatalf("case %d leaked sensitive detail: %s", i, body)
		}
		if i == 0 {
			if env := assertAPIError(t, rec, http.StatusInternalServerError, ErrCodeInternalError); env.Error.Message != "internal server error" {
				t.Fatalf("unknown error message = %q, want fixed safe message", env.Error.Message)
			}
		}
	}
}

func TestWriteJSONMarshalFailureReturnsJSONEnvelope(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, map[string]any{"bad": make(chan int)})
	assertAPIError(t, rec, http.StatusInternalServerError, ErrCodeInternalError)
}

func TestDecodeJSONBody(t *testing.T) {
	t.Parallel()

	type sampleReq struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	exactLimitBody := `{"name":"` + strings.Repeat("a", int(MaxJSONBodyBytes)-11) + `"}`
	overLimitBody := `{"name":"` + strings.Repeat("a", int(MaxJSONBodyBytes)-10) + `"}`
	trailingOverLimit := `{"name":"ok"}` + strings.Repeat(" ", int(MaxJSONBodyBytes))
	unknownFieldOverLimit := `{"extra":true}` + strings.Repeat(" ", int(MaxJSONBodyBytes))
	malformedOverLimit := `{bad}` + strings.Repeat(" ", int(MaxJSONBodyBytes))
	twoValuesOverLimit := `{"name":"ok"}{"name":"two"}` + strings.Repeat(" ", int(MaxJSONBodyBytes))

	cases := []struct {
		name       string
		body       string
		nilBody    bool
		wantStatus int
		wantCode   string
		wantName   string
	}{
		{name: "valid with trailing whitespace", body: "{\"name\":\"eri\",\"count\":2} \n\t ", wantName: "eri"},
		{name: "exact 1 MiB limit succeeds", body: exactLimitBody, wantName: strings.Repeat("a", int(MaxJSONBodyBytes)-11)},
		{name: "over 1 MiB returns 413", body: overLimitBody, wantStatus: http.StatusRequestEntityTooLarge, wantCode: ErrCodeRequestTooLarge},
		{name: "trailing whitespace over 1 MiB returns 413", body: trailingOverLimit, wantStatus: http.StatusRequestEntityTooLarge, wantCode: ErrCodeRequestTooLarge},
		{name: "unknown field over 1 MiB returns 413", body: unknownFieldOverLimit, wantStatus: http.StatusRequestEntityTooLarge, wantCode: ErrCodeRequestTooLarge},
		{name: "malformed JSON over 1 MiB returns 413", body: malformedOverLimit, wantStatus: http.StatusRequestEntityTooLarge, wantCode: ErrCodeRequestTooLarge},
		{name: "two JSON values over 1 MiB returns 413", body: twoValuesOverLimit, wantStatus: http.StatusRequestEntityTooLarge, wantCode: ErrCodeRequestTooLarge},
		{name: "unknown field", body: `{"name":"eri","extra":true}`, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "trailing second JSON value", body: `{"name":"eri"}{"name":"two"}`, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "trailing garbage", body: `{"name":"eri"} trailing`, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "empty body", body: "", wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "whitespace-only body", body: "   \n ", wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "nil body", nilBody: true, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "truncated JSON", body: `{"name":"eri"`, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "malformed syntax", body: `{bad}`, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
		{name: "wrong field type", body: `{"name":"eri","count":"not-int"}`, wantStatus: http.StatusBadRequest, wantCode: ErrCodeInvalidInput},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var r io.Reader
			if !tc.nilBody {
				r = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/test", r)
			if tc.nilBody {
				req.Body = nil
			}
			rec := httptest.NewRecorder()

			var dst sampleReq
			err := decodeJSONBody(rec, req, &dst)
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("decodeJSONBody() unexpected error: %v", err)
				}
				if dst.Name != tc.wantName {
					t.Fatalf("dst.Name len=%d, want len=%d", len(dst.Name), len(tc.wantName))
				}
				return
			}
			if err == nil {
				t.Fatalf("decodeJSONBody() err = nil, want %d %s", tc.wantStatus, tc.wantCode)
			}
			writeAPIError(rec, err)
			env := assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
			if tc.wantStatus == http.StatusRequestEntityTooLarge {
				if got, ok := env.Error.Details["max_bytes"].(float64); !ok || int64(got) != MaxJSONBodyBytes {
					t.Fatalf("details.max_bytes = %#v, want %d", env.Error.Details["max_bytes"], MaxJSONBodyBytes)
				}
			}
		})
	}

	t.Run("non-pointer dst maps to 500", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodPost, "/api/test", strings.NewReader(`{"name":"eri"}`))
		rec := httptest.NewRecorder()
		err := decodeJSONBody(rec, req, sampleReq{})
		if err == nil {
			t.Fatalf("decodeJSONBody(non-pointer) err = nil, want error")
		}
		writeAPIError(rec, err)
		assertAPIError(t, rec, http.StatusInternalServerError, ErrCodeInternalError)
	})
}

func TestParsePageParams(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		query     string
		want      PageParams
		wantError bool
	}{
		{"defaults", "", PageParams{Limit: DefaultPageLimit}, false},
		{"marker and min limit", "?marker=sess_01&limit=1", PageParams{Marker: "sess_01", Limit: 1}, false},
		{"max limit", "?limit=200", PageParams{Limit: MaxPageLimit}, false},
		{"zero limit", "?limit=0", PageParams{}, true},
		{"negative limit", "?limit=-5", PageParams{}, true},
		{"over max limit", "?limit=201", PageParams{}, true},
		{"non-integer limit", "?limit=abc", PageParams{}, true},
		{"empty limit", "?limit=", PageParams{}, true},
		{"duplicate limit", "?limit=10&limit=20", PageParams{}, true},
		{"duplicate marker", "?marker=a&marker=b", PageParams{}, true},
		{"malformed limit escape", "?limit=%ZZ", PageParams{}, true},
		{"duplicate limit with malformed escape", "?limit=1&limit=%ZZ", PageParams{}, true},
		{"malformed marker escape", "?marker=%ZZ", PageParams{}, true},
		{"semicolon query separator", "?limit=1;marker=a", PageParams{}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/api/items"+tc.query, http.NoBody)
			got, err := parsePageParams(req)
			if tc.wantError {
				if err == nil {
					t.Fatalf("parsePageParams(%q) err = nil, want error", tc.query)
				}
				rec := httptest.NewRecorder()
				writeAPIError(rec, err)
				assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parsePageParams(%q) = (%+v, %v), want (%+v, nil)", tc.query, got, err, tc.want)
			}
		})
	}
}

func TestPaginateByKey(t *testing.T) {
	t.Parallel()

	type item struct {
		ID string `json:"id"`
	}
	idKey := func(v item) string { return v.ID }
	five := []item{{ID: "i1"}, {ID: "i2"}, {ID: "i3"}, {ID: "i4"}, {ID: "i5"}}

	t.Run("nil input serializes empty array not null", func(t *testing.T) {
		t.Parallel()
		page, err := paginateByKey[item](nil, "", DefaultPageLimit, idKey)
		if err != nil {
			t.Fatalf("paginateByKey(nil) error: %v", err)
		}
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatalf("json.Marshal() error: %v", err)
		}
		if got, want := string(raw), `{"items":[],"next_marker":"","has_more":false}`; got != want {
			t.Fatalf("json = %s, want %s", got, want)
		}
	})

	t.Run("exact page boundary and multi-page walk", func(t *testing.T) {
		t.Parallel()
		exact, err := paginateByKey(five, "", 5, idKey)
		if err != nil || !reflect.DeepEqual(exact.Items, five) || exact.HasMore || exact.NextMarker != "" {
			t.Fatalf("exact page = (%+v, %v)", exact, err)
		}

		var collected []item
		marker, pages := "", 0
		for {
			page, err := paginateByKey(five, marker, 2, idKey)
			if err != nil {
				t.Fatalf("page %d error: %v", pages, err)
			}
			collected = append(collected, page.Items...)
			pages++
			if !page.HasMore {
				if page.NextMarker != "" {
					t.Fatalf("final page next_marker = %q, want empty", page.NextMarker)
				}
				break
			}
			marker = page.NextMarker
		}
		if pages != 3 || !reflect.DeepEqual(collected, five) {
			t.Fatalf("walk pages=%d collected=%+v, want 3 pages matching %+v", pages, collected, five)
		}

		tail, err := paginateByKey(five, "i5", 2, idKey)
		if err != nil || tail.Items == nil || len(tail.Items) != 0 || tail.HasMore || tail.NextMarker != "" {
			t.Fatalf("tail page = (%+v, %v), want non-nil empty page", tail, err)
		}
	})

	t.Run("invalid markers limits and key errors", func(t *testing.T) {
		t.Parallel()
		badCases := []struct {
			name       string
			items      []item
			marker     string
			limit      int
			keyFn      func(item) string
			wantStatus int
			wantCode   string
		}{
			{"unknown marker", five, "missing", 2, idKey, http.StatusBadRequest, ErrCodeInvalidInput},
			{"marker on empty slice", nil, "i1", 2, idKey, http.StatusBadRequest, ErrCodeInvalidInput},
			{"zero limit", five, "", 0, idKey, http.StatusBadRequest, ErrCodeInvalidInput},
			{"over max limit", five, "", MaxPageLimit + 1, idKey, http.StatusBadRequest, ErrCodeInvalidInput},
			{"nil keyFn", five, "", 2, nil, http.StatusInternalServerError, ErrCodeInternalError},
			{"empty key when hasMore", []item{{ID: ""}, {ID: "i2"}}, "", 1, idKey, http.StatusInternalServerError, ErrCodeInternalError},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := paginateByKey(tc.items, tc.marker, tc.limit, tc.keyFn)
				if err == nil {
					t.Fatalf("paginateByKey(%s) err = nil, want %d %s", tc.name, tc.wantStatus, tc.wantCode)
				}
				rec := httptest.NewRecorder()
				writeAPIError(rec, err)
				assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
			})
		}
	})
}

func TestWithSnapshotSeqHeaderSamplesBeforeHandlerConcurrently(t *testing.T) {
	t.Parallel()

	srv, rt := newTestServer(t)
	for range 2 {
		if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "sess_init"}); err != nil {
			t.Fatalf("Publish init event error: %v", err)
		}
	}

	enteredCh := make(chan struct{})
	publishedCh := make(chan struct{})
	pubErrCh := make(chan error, 1)

	go func() {
		<-enteredCh
		var pubErr error
		for range 3 {
			if _, err := rt.Events().Publish(core.Event{Type: core.EventSessionUpdated, SessionID: "sess_concurrent"}); err != nil {
				pubErr = err
				break
			}
		}
		pubErrCh <- pubErr
		close(publishedCh)
	}()

	handler := srv.withSnapshotSeqHeader(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(enteredCh)
		<-publishedCh
		writeJSON(w, http.StatusOK, map[string]uint64{"observed_seq": rt.Events().SnapshotSeq()})
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/snapshot-test", http.NoBody))

	if err := <-pubErrCh; err != nil {
		t.Fatalf("concurrent Publish error: %v", err)
	}
	if got := rec.Header().Get(SnapshotSeqHeader); got != "2" {
		t.Fatalf("%s = %q, want \"2\" (sampled strictly before handler execution)", SnapshotSeqHeader, got)
	}
	var body map[string]uint64
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response error: %v", err)
	}
	if body["observed_seq"] != 5 {
		t.Fatalf("handler observed_seq = %d, want 5", body["observed_seq"])
	}
}

func TestWithSnapshotSeqHeaderSkipsWhenNilRuntime(t *testing.T) {
	t.Parallel()
	var nilSrv *Server
	h := nilSrv.withSnapshotSeqHeader(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", http.NoBody))
	if rec.Code != http.StatusOK || rec.Header().Get(SnapshotSeqHeader) != "" {
		t.Fatalf("status=%d %s=%q, want 200 and empty header", rec.Code, SnapshotSeqHeader, rec.Header().Get(SnapshotSeqHeader))
	}
}

func TestWithAPIEnvelopePreservesPathValueFlusherAndJSONErrors(t *testing.T) {
	t.Parallel()

	srv, _ := newTestServer(t)
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, canFlush := w.(http.Flusher)
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "can_flush": canFlush})
	})
	apiMux.HandleFunc("GET /api/dir/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	h := srv.withAPIEnvelope(apiMux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/items/item_42", http.NoBody))
	if rec.Code != http.StatusOK || rec.Header().Get(SnapshotSeqHeader) != "0" {
		t.Fatalf("GET item status=%d seq=%q", rec.Code, rec.Header().Get(SnapshotSeqHeader))
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if body["id"] != "item_42" || body["can_flush"] != true {
		t.Fatalf("body = %v, want id=item_42 can_flush=true", body)
	}

	rec405 := httptest.NewRecorder()
	h.ServeHTTP(rec405, httptest.NewRequest(http.MethodPost, "/api/items/item_42", http.NoBody))
	if allow := rec405.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
		t.Fatalf("Allow = %q, want GET", allow)
	}
	assertAPIError(t, rec405, http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed)

	rec301 := httptest.NewRecorder()
	h.ServeHTTP(rec301, httptest.NewRequest(http.MethodGet, "/api/dir", http.NoBody))
	if rec301.Code != http.StatusMovedPermanently || rec301.Header().Get("Location") != "/api/dir/" {
		t.Fatalf("redirect status=%d Location=%q, want 301 /api/dir/", rec301.Code, rec301.Header().Get("Location"))
	}
}
