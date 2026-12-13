package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestInboxControlHTTPContract(t *testing.T) {
	t.Parallel()
	_, rt, h := newRunControlTestServer(t, nil)
	sess := mustCreateTestSession(t, rt, store.Session{Paused: true})
	ev, _, err := rt.SendUserMessage(t.Context(), core.SendUserMessageRequest{
		SessionID: sess.ID, IdempotencyKey: "withdraw", Text: "private body",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/inbox/" + ev.ID
	post := func(path, body string) *httptest.ResponseRecorder {
		return doSessionRequest(h, http.MethodPost, path, body)
	}
	for _, action := range []string{"/cancel", "/expedite"} {
		for _, body := range []string{"", "null", "[]", `{"event_id":"other"}`, "{} {}"} {
			assertAPIError(t, post(path+action, body), http.StatusBadRequest, ErrCodeInvalidInput)
		}
		assertAPIError(t, post("/api/inbox/%20"+action, "{}"), http.StatusBadRequest, ErrCodeInvalidInput)
		assertAPIError(t, post("/api/inbox/missing"+action, "{}"), http.StatusNotFound, ErrCodeNotFound)
	}
	assertAPIError(t, post(path+"/expedite", "{}"), http.StatusConflict, ErrCodeConflict)
	for _, want := range []bool{true, false} {
		rec := post(path+"/cancel", "{}")
		body := decodeBodyJSON[map[string]any](t, rec)
		snapshot := decodeBodyJSON[map[string]any](t, doSessionRequest(h, http.MethodGet, path, ""))
		if rec.Code != http.StatusOK || len(body) != 2 || body["canceled"] != want || !reflect.DeepEqual(body["event"], snapshot) ||
			snapshot["status"] != "discarded" || snapshot["discarded_at"] == nil || snapshot["claimed_at"] != nil {
			t.Fatalf("cancel = %d %v, snapshot = %v", rec.Code, body, snapshot)
		}
	}
	assertAPIError(t, post(path+"/expedite", "{}"), http.StatusConflict, ErrCodeInvalidTransition)
	sess, err = rt.ResumeSession(t.Context(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	s, err := rt.Steer(t.Context(), core.SteerRequest{SessionID: sess.ID, IdempotencyKey: "idle", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	path = "/api/inbox/" + s.EventID
	setArchived := func(archived bool) {
		t.Helper()
		body := fmt.Sprintf(`{"version":%d,"archived":%t}`, sess.Version, archived)
		rec := doSessionRequest(h, http.MethodPatch, "/api/sessions/"+sess.ID, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("archive = %d %s", rec.Code, rec.Body.String())
		}
		sess.Version = decodeBodyJSON[sessionResponse](t, rec).Version
	}
	setArchived(true)
	assertAPIError(t, post(path+"/expedite", "{}"), http.StatusConflict, ErrCodeConflict)
	setArchived(false)
	rec := post(path+"/expedite", "{}")
	body := decodeBodyJSON[map[string]any](t, rec)
	snapshot := decodeBodyJSON[map[string]any](t, doSessionRequest(h, http.MethodGet, path, ""))
	if rec.Code != http.StatusOK || len(body) != 3 || body["disposition"] != "queued" || body["aborted_run_id"] != "" ||
		!reflect.DeepEqual(body["event"], snapshot) || snapshot["status"] != "pending" || snapshot["run_id"] != "" {
		t.Fatalf("expedite = %d %v, snapshot = %v", rec.Code, body, snapshot)
	}
}

func TestInboxControlHTTPExpediteStreamRetryAcrossBatches(t *testing.T) {
	t.Parallel()
	steps := make(chan int, 4)
	release := make(chan struct{})
	prov := &scriptedStreamProvider{stepFn: func(ctx context.Context, idx int, _ *model.GenerateRequest) ([]model.StreamEvent, error) {
		steps <- idx
		if idx < 2 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		}
		return []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "done"},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}, nil
	}}
	_, rt, h := newRunControlTestServer(t, prov, core.WithCoalesceLimit(1))
	sess := mustCreateTestSession(t, rt, store.Session{})
	mustStartTestScheduler(t, rt)
	send := func(key string) store.InboxEvent {
		t.Helper()
		ev, _, err := rt.SendUserMessage(t.Context(), core.SendUserMessageRequest{SessionID: sess.ID, IdempotencyKey: key, Text: key})
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	await := func(want int) {
		t.Helper()
		select {
		case idx := <-steps:
			if idx != want {
				t.Fatalf("step = %d, want %d", idx, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("stream %d did not start", want)
		}
	}
	send("seed")
	await(0)
	first, err := rt.Steer(t.Context(), core.SteerRequest{SessionID: sess.ID, IdempotencyKey: "first", Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/inbox/" + send("second").ID
	expedite := func(path string, want core.ExpediteDisposition, aborted string) {
		t.Helper()
		rec := doSessionRequest(h, http.MethodPost, path+"/expedite", "{}")
		res := decodeBodyJSON[expediteInboxResponse](t, rec)
		if rec.Code != http.StatusOK || res.Disposition != want || res.AbortedRunID != aborted || "/api/inbox/"+res.Event.EventID != path {
			t.Fatalf("expedite = %d %s", rec.Code, rec.Body.String())
		}
	}
	expedite(path, core.ExpediteInterrupted, first.RunID)
	await(1)
	// The replacement Run only claimed the FIFO head. Retrying the second
	// (still pending) event must leave this stream alive.
	expedite(path, core.ExpediteQueued, "")
	firstPath := "/api/inbox/" + first.EventID
	expedite(firstPath, core.ExpediteAlreadyClaimed, "")
	assertAPIError(t, doSessionRequest(h, http.MethodPost, firstPath+"/cancel", "{}"), http.StatusConflict, ErrCodeInvalidTransition)
	close(release)
	await(2)
	runs := waitForRunStatus(t, rt, sess.ID, 3, store.RunStatusCompleted)
	if runs[0].Status != store.RunStatusAborted || runs[1].Status != store.RunStatusCompleted {
		t.Fatalf("unexpected runs: %+v", runs)
	}
	expedite(path, core.ExpediteAlreadyClaimed, "")
}
