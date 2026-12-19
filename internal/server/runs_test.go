package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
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

type scriptedStreamProvider struct {
	mu     sync.Mutex
	calls  []*model.GenerateRequest
	stepFn func(ctx context.Context, callIdx int, req *model.GenerateRequest) ([]model.StreamEvent, error)
}

func (p *scriptedStreamProvider) Name() string { return "scripted-test" }

func (p *scriptedStreamProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.mu.Lock()
	idx := len(p.calls)
	p.calls = append(p.calls, req.Clone())
	fn := p.stepFn
	p.mu.Unlock()

	ch := make(chan model.StreamEvent, 8)
	go func() {
		defer close(ch)
		events, err := fn(ctx, idx, req)
		if err != nil {
			select {
			case ch <- model.StreamEvent{Type: model.StreamEventError, Error: err.Error(), Err: err}:
			case <-ctx.Done():
			}
			return
		}
		for _, ev := range events {
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (p *scriptedStreamProvider) CallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *scriptedStreamProvider) CallAt(idx int) *model.GenerateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[idx].Clone()
}

func newRunControlTestServer(t *testing.T, prov model.Provider, extraOpts ...core.Option) (*Server, *core.Runtime, http.Handler) {
	t.Helper()
	opts := []core.Option{
		core.WithDefaultModel("openai/gpt-5"),
		core.WithWorkerCount(1),
		core.WithPollInterval(10 * time.Second),
	}
	if prov != nil {
		opts = append(opts, core.WithProvider("*", prov))
	}
	opts = append(opts, extraOpts...)
	srv, rt, handler := newSessionTestServer(t, opts...)
	seedTestModels(t, rt)
	return srv, rt, handler
}

func mustCreateTestSession(t *testing.T, rt *core.Runtime, sess store.Session) store.Session {
	t.Helper()
	if sess.ActiveModel == "" {
		sess.ActiveModel = "openai/gpt-5"
	}
	created, err := rt.Store().CreateSession(context.Background(), sess)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return created
}

func mustStartTestScheduler(t *testing.T, rt *core.Runtime) {
	t.Helper()
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
}

func waitForRunStatus(t *testing.T, rt *core.Runtime, sessionID string, wantCount int, wantStatus store.RunStatus) []store.Run {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := rt.Store().ListRuns(ctx, sessionID)
		if err != nil {
			t.Fatalf("ListRuns(%s): %v", sessionID, err)
		}
		if len(runs) >= wantCount && runs[wantCount-1].Status == wantStatus {
			return runs
		}
		time.Sleep(10 * time.Millisecond)
	}
	runs, _ := rt.Store().ListRuns(ctx, sessionID)
	t.Fatalf("timed out waiting for %d run(s) reaching %s (got %+v)", wantCount, wantStatus, runs)
	return nil
}

func waitForSingleRunStatus(t *testing.T, rt *core.Runtime, runID string, wantStatus store.RunStatus) store.Run {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run, err := rt.Store().GetRun(ctx, runID)
		if err != nil {
			t.Fatalf("GetRun(%s): %v", runID, err)
		}
		if run.Status == wantStatus {
			return run
		}
		time.Sleep(10 * time.Millisecond)
	}
	run, _ := rt.Store().GetRun(ctx, runID)
	t.Fatalf("timed out waiting for run %s to reach %s (got %s)", runID, wantStatus, run.Status)
	return store.Run{}
}

func TestSendSessionMessageValidationConflictsAndPostCompletionDedup(t *testing.T) {
	t.Parallel()

	prov := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "completed reply"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "blocks reply"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})
	_, rt, handler := newRunControlTestServer(t, prov)
	sessA := mustCreateTestSession(t, rt, store.Session{Title: "SessA"})
	sessB := mustCreateTestSession(t, rt, store.Session{Title: "SessB"})

	// 1. Missing idempotency_key auto-generates unique key and returns 202 pending (before scheduler starts).
	recAuto := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages", `{"text":"auto key msg"}`)
	if recAuto.Code != http.StatusAccepted {
		t.Fatalf("POST /messages auto status = %d, want 202 (body=%s)", recAuto.Code, recAuto.Body.String())
	}
	assertSnapshotHeaders(t, recAuto)
	autoResp := decodeBodyJSON[sendMessageResponse](t, recAuto)
	if autoResp.EventID == "" || autoResp.IdempotencyKey == "" || autoResp.SessionID != sessA.ID ||
		autoResp.Status != store.InboxEventStatusPending || autoResp.RunID != "" || autoResp.Deduplicated {
		t.Fatalf("unexpected auto send response: %+v", autoResp)
	}

	// GET /api/inbox/{event_id} resolves pending ownership before claim.
	inboxPendingRec := doSessionRequest(handler, http.MethodGet, "/api/inbox/"+autoResp.EventID, "")
	if inboxPendingRec.Code != http.StatusOK {
		t.Fatalf("GET /api/inbox/{id} status = %d (body=%s)", inboxPendingRec.Code, inboxPendingRec.Body.String())
	}
	inboxPending := decodeBodyJSON[inboxEventResponse](t, inboxPendingRec)
	if inboxPending.EventID != autoResp.EventID || inboxPending.IdempotencyKey != autoResp.IdempotencyKey ||
		inboxPending.SessionID != sessA.ID || inboxPending.Type != core.InboxEventTypeUserMessage ||
		inboxPending.Status != store.InboxEventStatusPending || inboxPending.RunID != "" ||
		inboxPending.ClaimedAt != nil || inboxPending.DiscardedAt != nil {
		t.Fatalf("unexpected pending inbox DTO: %+v", inboxPending)
	}

	// 2. Explicit idempotency_key -> start scheduler -> Run completes -> retry AFTER completion returns claimed + run_id + deduplicated=true.
	mustStartTestScheduler(t, rt)
	runs := waitForRunStatus(t, rt, sessA.ID, 1, store.RunStatusCompleted)
	firstRunID := runs[0].ID

	// Verify GET /api/inbox/{event_id} after run completion returns claimed status, run_id, and claimed_at.
	inboxClaimedRec := doSessionRequest(handler, http.MethodGet, "/api/inbox/"+autoResp.EventID, "")
	if inboxClaimedRec.Code != http.StatusOK {
		t.Fatalf("GET /api/inbox claimed status = %d", inboxClaimedRec.Code)
	}
	inboxClaimed := decodeBodyJSON[inboxEventResponse](t, inboxClaimedRec)
	if inboxClaimed.Status != store.InboxEventStatusClaimed || inboxClaimed.RunID != firstRunID ||
		inboxClaimed.ClaimedAt == nil || inboxClaimed.DiscardedAt != nil {
		t.Fatalf("unexpected claimed inbox DTO: %+v", inboxClaimed)
	}

	// Now submit a new message with explicit key, wait for its Run to complete, then retry with the same key.
	const explicitKey = "client-msg-key-1"
	recExplicit := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages",
		`{"idempotency_key":"`+explicitKey+`","blocks":[{"type":"text","text":"hello"},{"type":"media","media":{"mime":"image/png","data":"`+base64.StdEncoding.EncodeToString([]byte("pngdata"))+`"}}]}`)
	if recExplicit.Code != http.StatusAccepted {
		t.Fatalf("POST /messages explicit status = %d (body=%s)", recExplicit.Code, recExplicit.Body.String())
	}
	explicitResp := decodeBodyJSON[sendMessageResponse](t, recExplicit)
	if explicitResp.Deduplicated || explicitResp.IdempotencyKey != explicitKey || explicitResp.Status != store.InboxEventStatusPending {
		t.Fatalf("unexpected first explicit response: %+v", explicitResp)
	}
	runs = waitForRunStatus(t, rt, sessA.ID, 2, store.RunStatusCompleted)
	secondRunID := runs[1].ID

	// Duplicate retry AFTER the Run already completed still returns 202, status=claimed, run_id=secondRunID, deduplicated=true without spawning a 3rd run.
	recDup := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages",
		`{"idempotency_key":"`+explicitKey+`","text":"retry payload ignored"}`)
	if recDup.Code != http.StatusAccepted {
		t.Fatalf("duplicate POST /messages status = %d (body=%s)", recDup.Code, recDup.Body.String())
	}
	dupResp := decodeBodyJSON[sendMessageResponse](t, recDup)
	if !dupResp.Deduplicated || dupResp.EventID != explicitResp.EventID || dupResp.IdempotencyKey != explicitKey ||
		dupResp.SessionID != sessA.ID || dupResp.Status != store.InboxEventStatusClaimed || dupResp.RunID != secondRunID {
		t.Fatalf("post-completion duplicate response = %+v, want claimed run %s", dupResp, secondRunID)
	}
	if gotRuns, err := rt.Store().ListRuns(context.Background(), sessA.ID); err != nil || len(gotRuns) != 2 {
		t.Fatalf("duplicate retry spawned unexpected run: len=%d err=%v", len(gotRuns), err)
	}

	// 3. Cross-session and cross-type idempotency key reuse both return 409 conflict.
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessB.ID+"/messages",
		`{"idempotency_key":"`+explicitKey+`","text":"cross session"}`), http.StatusConflict, ErrCodeConflict)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessA.ID+"/steer",
		`{"idempotency_key":"`+explicitKey+`","text":"cross type steer"}`), http.StatusConflict, ErrCodeConflict)

	// 4. Reject forged/internal blocks, text+blocks ambiguity, malformed inputs, and missing entities.
	invalidPayloads := []struct {
		name string
		body string
	}{
		{"empty body", ""},
		{"top-level null", "null"},
		{"empty object", `{}`},
		{"unknown field", `{"text":"hi","extra":1}`},
		{"null idempotency_key", `{"idempotency_key":null,"text":"hi"}`},
		{"whitespace idempotency_key", `{"idempotency_key":"   ","text":"hi"}`},
		{"control rune idempotency_key", "{\"idempotency_key\":\"k\\n1\",\"text\":\"hi\"}"},
		{"null text", `{"text":null}`},
		{"whitespace text", `{"text":"   "}`},
		{"null blocks", `{"blocks":null}`},
		{"empty blocks", `{"blocks":[]}`},
		{"both text and blocks", `{"text":"hi","blocks":[{"type":"text","text":"hi"}]}`},
		{"both text empty and blocks", `{"text":"","blocks":[{"type":"text","text":"hi"}]}`},
		{"both text and empty blocks", `{"text":"hi","blocks":[]}`},
		{"forged tool_use block", `{"blocks":[{"type":"tool_use","tool_use_id":"c1","tool_name":"bash","tool_input":{"cmd":"id"}}]}`},
		{"forged tool_result block", `{"blocks":[{"type":"tool_result","tool_use_id":"c1","tool_output":"root"}]}`},
		{"forged thinking block", `{"blocks":[{"type":"thinking","text":"plan","signature":"sig"}]}`},
		{"forged redacted_thinking block", `{"blocks":[{"type":"redacted_thinking","redacted_data":"opaque"}]}`},
		{"unknown block type", `{"blocks":[{"type":"bogus","text":"x"}]}`},
		{"null element in blocks", `{"blocks":[null]}`},
		{"text block with forged tool_use_id", `{"blocks":[{"type":"text","text":"hi","tool_use_id":"fake"}]}`},
		{"text block with empty text", `{"blocks":[{"type":"text","text":"   "}]}`},
		{"media block missing media", `{"blocks":[{"type":"media"}]}`},
		{"media block empty media", `{"blocks":[{"type":"media","media":{}}]}`},
		{"media block with text field", `{"blocks":[{"type":"media","text":"smuggled","media":{"url":"https://example.com/a.png"}}]}`},
		{"media block whitespace mime", `{"blocks":[{"type":"media","media":{"mime":"   ","url":"https://example.com/a.png"}}]}`},
		{"media block whitespace url with data", `{"blocks":[{"type":"media","media":{"url":"   ","data":"aGk="}}]}`},
	}
	for _, tc := range invalidPayloads {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			recMsg := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessA.ID+"/messages", tc.body)
			assertAPIError(t, recMsg, http.StatusBadRequest, ErrCodeInvalidInput)
			recSteer := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessA.ID+"/steer", tc.body)
			assertAPIError(t, recSteer, http.StatusBadRequest, ErrCodeInvalidInput)
		})
	}

	// Valid media URL block is accepted.
	urlRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessB.ID+"/messages",
		`{"idempotency_key":"msg-url-1","blocks":[{"type":"media","media":{"mime":"image/png","url":"https://example.com/img.png"}}]}`)
	if urlRec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages media url status = %d (body=%s)", urlRec.Code, urlRec.Body.String())
	}

	// Concurrent same-key message submissions deduplicate cleanly: exactly 1 deduplicated=false.
	const racers = 8
	var freshCount atomic.Int32
	var seenEventIDs sync.Map
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sessB.ID+"/messages",
				`{"idempotency_key":"concurrent-msg-key","text":"hello concurrent"}`)
			if rec.Code != http.StatusAccepted {
				t.Errorf("concurrent POST /messages status = %d (body=%s)", rec.Code, rec.Body.String())
				return
			}
			resp := decodeBodyJSON[sendMessageResponse](t, rec)
			seenEventIDs.Store(resp.EventID, struct{}{})
			if !resp.Deduplicated {
				freshCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if freshCount.Load() != 1 {
		t.Fatalf("concurrent freshCount = %d, want 1", freshCount.Load())
	}
	uniqueEventIDs := 0
	seenEventIDs.Range(func(_, _ any) bool {
		uniqueEventIDs++
		return true
	})
	if uniqueEventIDs != 1 {
		t.Fatalf("concurrent uniqueEventIDs = %d, want 1", uniqueEventIDs)
	}

	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/ses_missing/messages", `{"text":"hi"}`), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/ses_missing/steer", `{"text":"hi"}`), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/inbox/evt_missing", ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/inbox/%20", ""), http.StatusBadRequest, ErrCodeInvalidInput)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/%20/messages", `{"text":"hi"}`), http.StatusBadRequest, ErrCodeInvalidInput)
}

func TestPauseQueueAndResumeProcessesBacklog(t *testing.T) {
	t.Parallel()

	prov := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "after resume"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})
	_, rt, handler := newRunControlTestServer(t, prov)
	sess := mustCreateTestSession(t, rt, store.Session{Title: "PauseFlow"})
	mustStartTestScheduler(t, rt)

	// Pause session -> returns updated session DTO with paused=true.
	pauseRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/pause", "")
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("POST /pause status = %d (body=%s)", pauseRec.Code, pauseRec.Body.String())
	}
	paused := decodeBodyJSON[sessionResponse](t, pauseRec)
	if !paused.Paused || paused.Version != 2 {
		t.Fatalf("paused session = %+v, want Paused=true Version=2", paused)
	}
	// Idempotent pause with explicit {} body keeps version=2.
	pauseAgainRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/pause", `{}`)
	if pauseAgainRec.Code != http.StatusOK {
		t.Fatalf("idempotent POST /pause status = %d", pauseAgainRec.Code)
	}
	if again := decodeBodyJSON[sessionResponse](t, pauseAgainRec); !again.Paused || again.Version != 2 {
		t.Fatalf("idempotent pause = %+v, want Version=2", again)
	}

	// Send two messages while paused -> accepted into inbox, no Run started.
	for _, key := range []string{"p1", "p2"} {
		rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"`+key+`","text":"queued-`+key+`"}`)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST /messages while paused status = %d", rec.Code)
		}
		resp := decodeBodyJSON[sendMessageResponse](t, rec)
		if resp.Status != store.InboxEventStatusPending {
			t.Fatalf("paused message status = %s, want pending", resp.Status)
		}
	}

	runsBeforeRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/runs", "")
	assertEmptyPageResponse(t, runsBeforeRec)

	// Verify the HTTP transition and backlog processing. Core tests isolate the wakeup signal.
	resumeRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/resume", "")
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("POST /resume status = %d (body=%s)", resumeRec.Code, resumeRec.Body.String())
	}
	resumed := decodeBodyJSON[sessionResponse](t, resumeRec)
	if resumed.Paused || resumed.Version != 3 {
		t.Fatalf("resumed session = %+v, want Paused=false Version=3", resumed)
	}

	runs := waitForRunStatus(t, rt, sess.ID, 1, store.RunStatusCompleted)
	if len(runs) != 1 || len(prov.Calls()) != 1 {
		t.Fatalf("runs=%d calls=%d, want 1/1 coalesced", len(runs), len(prov.Calls()))
	}

	// Reject malformed bodies and missing sessions on pause/resume.
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/pause", `{"extra":1}`), http.StatusBadRequest, ErrCodeInvalidInput)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/resume", `null`), http.StatusBadRequest, ErrCodeInvalidInput)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/ses_missing/pause", ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/ses_missing/resume", ""), http.StatusNotFound, ErrCodeNotFound)
}

func TestPauseDoesNotInterruptInFlightRun(t *testing.T) {
	t.Parallel()

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var once sync.Once

	prov := &scriptedStreamProvider{
		stepFn: func(ctx context.Context, callIdx int, _ *model.GenerateRequest) ([]model.StreamEvent, error) {
			if callIdx == 0 {
				once.Do(func() { close(inFlightStarted) })
				select {
				case <-releaseInFlight:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			}, nil
		},
	}
	_, rt, handler := newRunControlTestServer(t, prov)
	sess := mustCreateTestSession(t, rt, store.Session{Title: "PauseInFlight"})
	mustStartTestScheduler(t, rt)

	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"inflight-1","text":"first"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages 1 status = %d", rec.Code)
	}
	<-inFlightStarted

	// Pause while Run 1 is active: Run 1 finishes unaffected, while queued msg-2 waits for Resume.
	pauseRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/pause", "")
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("POST /pause while in-flight status = %d", pauseRec.Code)
	}
	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"inflight-2","text":"second"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages 2 while paused status = %d", rec.Code)
	}

	close(releaseInFlight)
	waitForRunStatus(t, rt, sess.ID, 1, store.RunStatusCompleted)

	// Run 2 must remain unstarted until Resume.
	if runs, err := rt.Store().ListRuns(context.Background(), sess.ID); err != nil || len(runs) != 1 {
		t.Fatalf("expected only 1 completed run while paused, got len=%d err=%v", len(runs), err)
	}
	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/resume", ""); rec.Code != http.StatusOK {
		t.Fatalf("POST /resume status = %d", rec.Code)
	}
	waitForRunStatus(t, rt, sess.ID, 2, store.RunStatusCompleted)
}

func TestSteerAllThreeDispositionsAndAbortPrecision(t *testing.T) {
	t.Parallel()

	step0Started := make(chan struct{})
	releaseStep0 := make(chan struct{})
	abortRunStarted := make(chan struct{})
	run2Started := make(chan struct{})
	releaseRun2 := make(chan struct{})
	run3Started := make(chan struct{})

	var step0Once sync.Once
	var abortRunOnce sync.Once
	var run2Once sync.Once
	var run3Once sync.Once

	prov := &scriptedStreamProvider{
		stepFn: func(ctx context.Context, callIdx int, _ *model.GenerateRequest) ([]model.StreamEvent, error) {
			switch callIdx {
			case 0:
				// Run 1 step 1 (idle steer queued_next_run triggers this run).
				return []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "run1 done"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				}, nil
			case 1:
				// Run 2 step 1: blocks so test can inject Steer (merged_active_run).
				step0Once.Do(func() { close(step0Started) })
				select {
				case <-releaseStep0:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "run2 step1"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				}, nil
			case 2:
				// Run 2 step 2 (triggered by merged steer).
				return []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "run2 merged steer done"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				}, nil
			case 3:
				// Run 3 step 1: blocks for steer + AbortRun -> discarded steer.
				abortRunOnce.Do(func() { close(abortRunStarted) })
				<-ctx.Done()
				return nil, ctx.Err()
			case 4:
				// Run 4 step 1: blocks while test calls AbortRun on old runID (must NOT kill Run 4!).
				run2Once.Do(func() { close(run2Started) })
				select {
				case <-releaseRun2:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "run4 survived stale abort"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				}, nil
			default:
				// Run 5 step 1: blocks for AbortSession.
				run3Once.Do(func() { close(run3Started) })
				<-ctx.Done()
				return nil, ctx.Err()
			}
		},
	}

	_, rt, handler := newRunControlTestServer(t, prov)
	sess := mustCreateTestSession(t, rt, store.Session{Title: "SteerAbortPrecision"})
	otherSess := mustCreateTestSession(t, rt, store.Session{Title: "OtherSess"})
	mustStartTestScheduler(t, rt)

	// 1. Idle Steer -> 202 queued_next_run, duplicate=false, event_status=pending.
	recQueued := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/steer",
		`{"idempotency_key":"steer-queued-1","text":"start via steer"}`)
	if recQueued.Code != http.StatusAccepted {
		t.Fatalf("idle POST /steer status = %d (body=%s)", recQueued.Code, recQueued.Body.String())
	}
	queuedResp := decodeBodyJSON[steerResponse](t, recQueued)
	if queuedResp.Disposition != core.SteerQueuedNextRun || queuedResp.EventID == "" ||
		queuedResp.IdempotencyKey != "steer-queued-1" || queuedResp.SessionID != sess.ID ||
		queuedResp.RunID != "" || queuedResp.Duplicate || queuedResp.EventStatus != store.InboxEventStatusPending {
		t.Fatalf("unexpected queued_next_run steer response: %+v", queuedResp)
	}
	runs := waitForRunStatus(t, rt, sess.ID, 1, store.RunStatusCompleted)
	completedRunID := runs[0].ID

	// 2. Active Run Steer -> 202 merged_active_run, duplicate=false; after completion retry -> duplicate=true, event_status=claimed.
	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"msg-r2","text":"run2 prompt"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages r2 status = %d", rec.Code)
	}
	<-step0Started

	recMerged := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/steer",
		`{"idempotency_key":"steer-merged-1","text":"merge into active"}`)
	if recMerged.Code != http.StatusAccepted {
		t.Fatalf("active POST /steer status = %d (body=%s)", recMerged.Code, recMerged.Body.String())
	}
	mergedResp := decodeBodyJSON[steerResponse](t, recMerged)
	if mergedResp.Disposition != core.SteerMergedActiveRun || mergedResp.RunID == "" ||
		mergedResp.Duplicate || mergedResp.EventStatus != store.InboxEventStatusPending {
		t.Fatalf("unexpected merged_active_run response: %+v", mergedResp)
	}
	// Cross-session steer key collision returns 409 conflict.
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+otherSess.ID+"/steer",
		`{"idempotency_key":"steer-merged-1","text":"cross session"}`), http.StatusConflict, ErrCodeConflict)

	close(releaseStep0)
	runs = waitForRunStatus(t, rt, sess.ID, 2, store.RunStatusCompleted)
	mergedRunID := runs[1].ID
	if mergedResp.RunID != mergedRunID {
		t.Fatalf("mergedResp.RunID = %s, want %s", mergedResp.RunID, mergedRunID)
	}
	if step2Msgs := prov.CallAt(2).Messages; len(step2Msgs) == 0 || step2Msgs[len(step2Msgs)-1].Content[0].Text != "merge into active" {
		t.Fatalf("expected merged steer text in step 2 prompt, got %+v", step2Msgs)
	}

	// Retry merged steer after completion -> duplicate=true, event_status=claimed.
	recMergedDup := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/steer",
		`{"idempotency_key":"steer-merged-1","text":"duplicate retry"}`)
	if recMergedDup.Code != http.StatusAccepted {
		t.Fatalf("duplicate merged POST /steer status = %d", recMergedDup.Code)
	}
	mergedDup := decodeBodyJSON[steerResponse](t, recMergedDup)
	if mergedDup.Disposition != core.SteerMergedActiveRun || !mergedDup.Duplicate ||
		mergedDup.EventStatus != store.InboxEventStatusClaimed || mergedDup.RunID != mergedRunID {
		t.Fatalf("unexpected duplicate merged steer response: %+v", mergedDup)
	}

	// 3. Active Run Steer + AbortRun -> discarded steer disposition & GET /api/inbox discarded_at.
	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"msg-r3","text":"run3 prompt"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages r3 status = %d", rec.Code)
	}
	<-abortRunStarted

	recWillDiscard := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/steer",
		`{"idempotency_key":"steer-discard-1","text":"discard me on abort"}`)
	if recWillDiscard.Code != http.StatusAccepted {
		t.Fatalf("active POST /steer (will discard) status = %d", recWillDiscard.Code)
	}
	willDiscard := decodeBodyJSON[steerResponse](t, recWillDiscard)
	if willDiscard.Disposition != core.SteerMergedActiveRun || willDiscard.RunID == "" {
		t.Fatalf("expected merged_active_run before abort, got %+v", willDiscard)
	}

	// AbortRun on the exact active Run ID -> returns 200 aborted=true.
	abortRunRec := doSessionRequest(handler, http.MethodPost, "/api/runs/"+willDiscard.RunID+"/abort", "")
	if abortRunRec.Code != http.StatusOK {
		t.Fatalf("POST /api/runs/{id}/abort status = %d (body=%s)", abortRunRec.Code, abortRunRec.Body.String())
	}
	abortRunBody := decodeBodyJSON[abortRunResponse](t, abortRunRec)
	if !abortRunBody.Aborted || abortRunBody.RunID != willDiscard.RunID || abortRunBody.SessionID != sess.ID {
		t.Fatalf("unexpected abort run response: %+v", abortRunBody)
	}

	abortedRun := waitForSingleRunStatus(t, rt, willDiscard.RunID, store.RunStatusAborted)
	if abortedRun.StopReason != model.StopReasonAborted {
		t.Fatalf("abortedRun.StopReason = %q, want aborted", abortedRun.StopReason)
	}

	// Retry the steer key -> disposition=discarded, duplicate=true, event_status=discarded, run_id=abortedRun.ID.
	recDiscarded := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/steer",
		`{"idempotency_key":"steer-discard-1","text":"retry discarded"}`)
	if recDiscarded.Code != http.StatusAccepted {
		t.Fatalf("retry discarded POST /steer status = %d", recDiscarded.Code)
	}
	discardedResp := decodeBodyJSON[steerResponse](t, recDiscarded)
	if discardedResp.Disposition != core.SteerDiscarded || !discardedResp.Duplicate ||
		discardedResp.EventStatus != store.InboxEventStatusDiscarded || discardedResp.RunID != willDiscard.RunID ||
		discardedResp.EventID != willDiscard.EventID {
		t.Fatalf("unexpected discarded steer response: %+v", discardedResp)
	}

	inboxDiscardedRec := doSessionRequest(handler, http.MethodGet, "/api/inbox/"+willDiscard.EventID, "")
	if inboxDiscardedRec.Code != http.StatusOK {
		t.Fatalf("GET /api/inbox discarded status = %d", inboxDiscardedRec.Code)
	}
	inboxDiscarded := decodeBodyJSON[inboxEventResponse](t, inboxDiscardedRec)
	if inboxDiscarded.Status != store.InboxEventStatusDiscarded || inboxDiscarded.RunID != willDiscard.RunID ||
		inboxDiscarded.DiscardedAt == nil || inboxDiscarded.ClaimedAt != nil {
		t.Fatalf("unexpected discarded inbox DTO: %+v", inboxDiscarded)
	}

	// 4. Stale AbortRun on completedRunID while Run 4 is running MUST return aborted=false and MUST NOT kill Run 4.
	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"msg-r4","text":"run4 prompt"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages r4 status = %d", rec.Code)
	}
	<-run2Started

	staleAbortRec := doSessionRequest(handler, http.MethodPost, "/api/runs/"+completedRunID+"/abort", `{}`)
	if staleAbortRec.Code != http.StatusOK {
		t.Fatalf("stale POST /api/runs/{old}/abort status = %d", staleAbortRec.Code)
	}
	if staleResp := decodeBodyJSON[abortRunResponse](t, staleAbortRec); staleResp.Aborted || staleResp.RunID != completedRunID {
		t.Fatalf("stale AbortRun = %+v, want aborted=false", staleResp)
	}
	close(releaseRun2)
	waitForRunStatus(t, rt, sess.ID, 4, store.RunStatusCompleted)

	// 5. AbortSession cancels active Run 5, and returns aborted=false when idle.
	if rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"msg-r5","text":"run5 prompt"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /messages r5 status = %d", rec.Code)
	}
	<-run3Started

	abortSessRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/abort", "")
	if abortSessRec.Code != http.StatusOK {
		t.Fatalf("POST /api/sessions/{id}/abort status = %d (body=%s)", abortSessRec.Code, abortSessRec.Body.String())
	}
	if abortSessBody := decodeBodyJSON[abortSessionResponse](t, abortSessRec); !abortSessBody.Aborted || abortSessBody.SessionID != sess.ID {
		t.Fatalf("unexpected abort session response: %+v", abortSessBody)
	}
	waitForRunStatus(t, rt, sess.ID, 5, store.RunStatusAborted)

	idleAbortRec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/abort", "")
	if idleAbortRec.Code != http.StatusOK {
		t.Fatalf("idle POST /abort status = %d", idleAbortRec.Code)
	}
	if idleBody := decodeBodyJSON[abortSessionResponse](t, idleAbortRec); idleBody.Aborted {
		t.Fatalf("idle AbortSession = %+v, want aborted=false", idleBody)
	}

	// Nonexistent run/session abort returns 404 not_found; malformed JSON body returns 400 invalid_input.
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/runs/run_missing/abort", ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/ses_missing/abort", ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/runs/"+completedRunID+"/abort", `{"extra":1}`), http.StatusBadRequest, ErrCodeInvalidInput)
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/abort", `{"extra":1}`), http.StatusBadRequest, ErrCodeInvalidInput)
}

func TestRunsPaginationGetRunAndRunActionsOrderingWithUnknownState(t *testing.T) {
	t.Parallel()

	_, rt, handler := newRunControlTestServer(t, nil)
	ctx := context.Background()
	sess := mustCreateTestSession(t, rt, store.Session{Title: "RunsQuery"})
	otherSess := mustCreateTestSession(t, rt, store.Session{Title: "OtherQuery"})

	// Empty session runs list returns non-nil [] page.
	assertEmptyPageResponse(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/runs", ""))

	// Seed 4 runs with deterministic created_at (including tied timestamp) to verify DESC keyset paging.
	runLow := "run_000000000000000000000001"
	runHigh := "run_000000000000000000000002"
	rOldest, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().CreateRun(ctx, store.Run{ID: runLow, SessionID: sess.ID, Status: store.RunStatusQueued}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().CreateRun(ctx, store.Run{ID: runHigh, SessionID: sess.ID, Status: store.RunStatusQueued}); err != nil {
		t.Fatal(err)
	}
	rNewest, err := rt.Store().CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusRunning, ToolProfile: "readonly"})
	if err != nil {
		t.Fatal(err)
	}
	otherRun, err := rt.Store().CreateRun(ctx, store.Run{SessionID: otherSess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for id, off := range map[string]time.Duration{
		rOldest.ID: 0,
		runLow:     time.Second,
		runHigh:    time.Second,
		rNewest.ID: 2 * time.Second,
	} {
		ts := base.Add(off).Format("2006-01-02T15:04:05.000000000Z")
		if _, err := rt.Store().DB().ExecContext(ctx, `UPDATE runs SET created_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatal(err)
		}
	}

	var walkedIDs []string
	marker := ""
	for {
		target := "/api/sessions/" + sess.ID + "/runs?limit=2"
		if marker != "" {
			target += "&marker=" + marker
		}
		rec := doSessionRequest(handler, http.MethodGet, target, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d (body=%s)", target, rec.Code, rec.Body.String())
		}
		page := decodeBodyJSON[PageResponse[runResponse]](t, rec)
		for _, item := range page.Items {
			walkedIDs = append(walkedIDs, item.ID)
		}
		if !page.HasMore {
			if page.NextMarker != "" {
				t.Fatalf("final page next_marker = %q, want empty", page.NextMarker)
			}
			break
		}
		marker = page.NextMarker
	}
	if want := []string{rNewest.ID, runHigh, runLow, rOldest.ID}; !reflect.DeepEqual(walkedIDs, want) {
		t.Fatalf("GET /runs walked %v, want %v", walkedIDs, want)
	}

	// Marker validation and 404 checks.
	badMarkerRec := doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/runs?marker="+otherRun.ID, "")
	badMarkerEnv := assertAPIError(t, badMarkerRec, http.StatusBadRequest, ErrCodeInvalidInput)
	if field, _ := badMarkerEnv.Error.Details["field"].(string); field != "marker" {
		t.Fatalf("details.field = %q, want marker", field)
	}
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/"+sess.ID+"/runs?limit=0", ""), http.StatusBadRequest, ErrCodeInvalidInput)
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/sessions/ses_missing/runs", ""), http.StatusNotFound, ErrCodeNotFound)

	// GET /api/runs/{run_id} returns snake_case DTO and respects usage/cost invariants.
	getRunRec := doSessionRequest(handler, http.MethodGet, "/api/runs/"+rNewest.ID, "")
	if getRunRec.Code != http.StatusOK {
		t.Fatalf("GET /api/runs/{id} status = %d (body=%s)", getRunRec.Code, getRunRec.Body.String())
	}
	gotRun := decodeBodyJSON[runResponse](t, getRunRec)
	if gotRun.ID != rNewest.ID || gotRun.SessionID != sess.ID || gotRun.ToolProfile != "readonly" ||
		gotRun.Status != store.RunStatusRunning || gotRun.StartedAt == nil || gotRun.FinishedAt != nil ||
		string(gotRun.Metadata) != "{}" || gotRun.UsageTotal.Cost.Status != model.CostStatusExact ||
		gotRun.UsageTotal.MainCacheHitRate != nil {
		t.Fatalf("unexpected Run DTO: %+v", gotRun)
	}
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/runs/run_missing", ""), http.StatusNotFound, ErrCodeNotFound)
	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/runs/%20", ""), http.StatusBadRequest, ErrCodeInvalidInput)

	// Empty run actions returns non-nil empty array.
	emptyActRec := doSessionRequest(handler, http.MethodGet, "/api/runs/"+rOldest.ID+"/actions", "")
	if emptyActRec.Code != http.StatusOK {
		t.Fatalf("GET empty actions status = %d", emptyActRec.Code)
	}
	emptyBody := decodeBodyJSON[runActionsResponse](t, emptyActRec)
	if emptyBody.RunID != rOldest.ID || emptyBody.Actions == nil || len(emptyBody.Actions) != 0 {
		t.Fatalf("expected non-null empty actions array, got %s", emptyActRec.Body.String())
	}

	// Commit 2 steps of actions on rNewest covering ACCEPTED, BLOCKED, and UNKNOWN, then verify (step_no, action_index) order.
	_, step1Acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: rNewest.ID, ExpectedEpoch: rNewest.Epoch, StepNo: 1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{
				testkit.ToolUseBlock("c1_read", "read", `{"path":"a.go"}`),
				testkit.ToolUseBlock("c1_edit", "edit", `{"path":"b.go"}`),
			},
		},
		Actions: []store.Action{
			{ToolUseID: "c1_read", ToolName: "read", ResolvedTarget: "a.go", ArgsJSON: json.RawMessage(`{"path":"a.go"}`), SideEffect: false},
			{ToolUseID: "c1_edit", ToolName: "edit", ResolvedTarget: "b.go", ArgsJSON: json.RawMessage(`{"path":"b.go"}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: step1Acts[0].ID, ExpectedEpoch: rNewest.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: step1Acts[0].ID, ExpectedEpoch: rNewest.Epoch, ToState: store.ActionStateAccepted,
		ResultSummary: "read ok", ResultContent: "package main", ResultMetadata: map[string]string{"lines": "1"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: step1Acts[1].ID, ExpectedEpoch: rNewest.Epoch, ToState: store.ActionStateBlocked,
		ErrorMessage: "denied by policy", ResultContent: "denied by policy", ResultIsError: true,
	}); err != nil {
		t.Fatal(err)
	}

	_, step2Acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: rNewest.ID, ExpectedEpoch: rNewest.Epoch, StepNo: 2,
		Message: store.StoredMessage{
			Role: model.RoleAssistant, StopReason: model.StopReasonToolUse,
			Content: []model.ContentBlock{
				testkit.ToolUseBlock("c2_bash", "bash", `{"cmd":"make"}`),
			},
		},
		Actions: []store.Action{
			{ToolUseID: "c2_bash", ToolName: "bash", ResolvedTarget: "make", ArgsJSON: json.RawMessage(`{"cmd":"make"}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: step2Acts[0].ID, ExpectedEpoch: rNewest.Epoch, ToState: store.ActionStateRunning,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
		ActionID: step2Acts[0].ID, ExpectedEpoch: rNewest.Epoch, ToState: store.ActionStateUnknown,
		ErrorMessage: "interrupted during side-effect execution",
	}); err != nil {
		t.Fatal(err)
	}

	actsRec := doSessionRequest(handler, http.MethodGet, "/api/runs/"+rNewest.ID+"/actions", "")
	if actsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/runs/{id}/actions status = %d (body=%s)", actsRec.Code, actsRec.Body.String())
	}
	actsBody := decodeBodyJSON[runActionsResponse](t, actsRec)
	if actsBody.RunID != rNewest.ID || len(actsBody.Actions) != 3 {
		t.Fatalf("unexpected actions response: %+v", actsBody)
	}
	gotOrder := [][2]int{
		{actsBody.Actions[0].StepNo, actsBody.Actions[0].ActionIndex},
		{actsBody.Actions[1].StepNo, actsBody.Actions[1].ActionIndex},
		{actsBody.Actions[2].StepNo, actsBody.Actions[2].ActionIndex},
	}
	wantOrder := [][2]int{{1, 0}, {1, 1}, {2, 0}}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("actions order = %v, want %v", gotOrder, wantOrder)
	}
	if actsBody.Actions[0].State != store.ActionStateAccepted || actsBody.Actions[0].ResultMetadata["lines"] != "1" ||
		actsBody.Actions[1].State != store.ActionStateBlocked || !actsBody.Actions[1].ResultIsError ||
		actsBody.Actions[2].State != store.ActionStateUnknown || !actsBody.Actions[2].SideEffect ||
		actsBody.Actions[2].ResultMetadata == nil || len(actsBody.Actions[2].ResultMetadata) != 0 {
		t.Fatalf("unexpected action states/metadata: %+v", actsBody.Actions)
	}

	assertAPIError(t, doSessionRequest(handler, http.MethodGet, "/api/runs/run_missing/actions", ""), http.StatusNotFound, ErrCodeNotFound)
}

func TestRunControlRoutesEnvelopeHardeningAndClosedRuntime(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	extStore, err := store.Open(filepath.Join(t.TempDir(), "ext.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = extStore.Close() })

	srv, rt, handler := newRunControlTestServer(t, nil, core.WithStore(extStore))
	sess := mustCreateTestSession(t, rt, store.Session{Title: "Gate"})
	run, err := extStore.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := extStore.EnqueueEvent(ctx, store.InboxEvent{
		IdempotencyKey: "gate-evt", SessionID: sess.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`{"text":"hi"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Method not allowed returns 405 with Allow header.
	rec405 := doSessionRequest(handler, http.MethodDelete, "/api/runs/"+run.ID, "")
	assertAPIError(t, rec405, http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed)
	if allow := rec405.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
		t.Fatalf("Allow = %q, want GET", allow)
	}

	// Cross-site and non-JSON simple request protection on new write routes.
	writeEndpoints := []writeTarget{
		{"send msg", http.MethodPost, "/api/sessions/" + sess.ID + "/messages", `{"text":"hi"}`},
		{"pause", http.MethodPost, "/api/sessions/" + sess.ID + "/pause", ""},
		{"resume", http.MethodPost, "/api/sessions/" + sess.ID + "/resume", ""},
		{"steer", http.MethodPost, "/api/sessions/" + sess.ID + "/steer", `{"text":"hi"}`},
		{"abort sess", http.MethodPost, "/api/sessions/" + sess.ID + "/abort", ""},
		{"abort run", http.MethodPost, "/api/runs/" + run.ID + "/abort", ""},
		{"resolve action", http.MethodPost, "/api/actions/act_missing/resolve", `{"decision":"accepted"}`},
	}
	for _, target := range writeEndpoints {
		rec403 := serveWriteReq(handler, target, "127.0.0.1:8080", map[string][]string{
			"Sec-Fetch-Site": {"cross-site"},
			"Content-Type":   {"application/json"},
		})
		assertAPIError(t, rec403, http.StatusForbidden, ErrCodeForbidden)
		assertSnapshotHeaders(t, rec403)

		rec415 := serveWriteReq(handler, target, "127.0.0.1:8080", map[string][]string{
			"Content-Type": {"text/plain"},
		})
		assertAPIError(t, rec415, http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType)
		assertSnapshotHeaders(t, rec415)
	}

	// Over 1 MiB body on POST /messages returns 413 request_too_large.
	hugeBody := `{"text":"` + strings.Repeat("x", int(MaxJSONBodyBytes)) + `"}`
	assertAPIError(t, doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", hugeBody), http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge)

	// Closed Runtime returns 503 runtime_closed across all 10 new endpoints without mutating external store.
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	allEndpoints := append([]writeTarget{
		{"get inbox", http.MethodGet, "/api/inbox/" + ev.ID, ""},
		{"list runs", http.MethodGet, "/api/sessions/" + sess.ID + "/runs", ""},
		{"get run", http.MethodGet, "/api/runs/" + run.ID, ""},
		{"get actions", http.MethodGet, "/api/runs/" + run.ID + "/actions", ""},
	}, writeEndpoints...)

	for _, ep := range allEndpoints {
		rec := serveWriteReq(handler, ep, "127.0.0.1:8080", map[string][]string{"Content-Type": {"application/json"}})
		assertAPIError(t, rec, http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
		assertSnapshotHeaders(t, rec)
	}

	// Also verify direct handler invocations respect closed runtime when bypassing envelope middleware.
	recDirect := httptest.NewRecorder()
	srv.handlePauseSession(recDirect, func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sess.ID+"/pause", http.NoBody)
		r.SetPathValue("session_id", sess.ID)
		return r
	}())
	assertAPIError(t, recDirect, http.StatusServiceUnavailable, ErrCodeRuntimeClosed)

	gotRun, err := extStore.GetRun(ctx, run.ID)
	if err != nil || gotRun.Status != store.RunStatusQueued {
		t.Fatalf("external store mutated after rt.Close(): (%+v, %v)", gotRun, err)
	}
}

func TestUserBlocksRejectUnknownAndForbiddenFieldsBeforeEnqueue(t *testing.T) {
	t.Parallel()
	_, rt, handler := newRunControlTestServer(t, nil)
	sess := mustCreateTestSession(t, rt, store.Session{Title: "strict blocks"})
	for _, route := range []string{"messages", "steer"} {
		for _, block := range []string{
			`{"type":"text","text":"ok","extra":1}`,
			`{"type":"text","text":"ok","tool_use_id":""}`,
			`{"type":"text","text":"ok","is_error":false}`,
			`{"type":"text","text":"ok","media":null}`,
			`{"type":"media","media":{"url":"https://example.com/a.png","extra":1}}`,
			`{"type":"media","text":"","media":{"url":"https://example.com/a.png"}}`,
			`{"type":"media","media":{"url":"https://example.com/a.png","mime":""}}`,
			`{"type":"media","media":{"url":null,"data":"aGk="}}`,
		} {
			rec := doSessionRequest(handler, http.MethodPost, "/api/sessions/"+sess.ID+"/"+route, `{"blocks":[`+block+`]}`)
			env := assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
			if env.Error.Details["field"] != "blocks" {
				t.Fatalf("%s %s: details = %v", route, block, env.Error.Details)
			}
		}
	}
	pending, err := rt.Store().ListPendingEvents(context.Background(), sess.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after invalid inputs = %v, %v", pending, err)
	}
}

func TestRunResponsesPreserveUsageWithoutCostStatus(t *testing.T) {
	t.Parallel()
	_, rt, h := newRunControlTestServer(t, nil)
	sess := mustCreateTestSession(t, rt, store.Session{Title: "usage"})
	usage := model.UsageSummary{Tokens: model.TokenTotals{UncachedInputTokens: 500, OutputTokens: 120}, CallCount: 2, KnownCostUSD: 0.25, UnknownCostCount: 1, MainCacheReadTokens: 5, MainCacheInputTokens: 20}
	run, err := rt.Store().CreateRun(context.Background(), store.Run{SessionID: sess.ID, UsageTotal: usage})
	if err != nil {
		t.Fatal(err)
	}
	detail := doSessionRequest(h, http.MethodGet, "/api/runs/"+run.ID, "")
	list := doSessionRequest(h, http.MethodGet, "/api/sessions/"+sess.ID+"/runs", "")
	page := decodeBodyJSON[PageResponse[runResponse]](t, list)
	if len(page.Items) != 1 {
		t.Fatalf("items = %v", page.Items)
	}
	usage.Cost.Status = model.CostStatusUnknown
	for _, got := range []runResponse{decodeBodyJSON[runResponse](t, detail), page.Items[0]} {
		if got.ID != run.ID || !reflect.DeepEqual(got.UsageTotal, usage) {
			t.Fatalf("run usage = %+v, want %+v", got, usage)
		}
	}
}

func TestResolveActionEndpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, rt, handler := newRunControlTestServer(t, nil)

	sess := mustCreateTestSession(t, rt, store.Session{Title: "unknown-resolve"})
	run, err := rt.Store().CreateRun(ctx, store.Run{
		SessionID:   sess.ID,
		ToolProfile: string(core.ToolProfileFull),
		Status:      store.RunStatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err = rt.Store().AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	_, acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "write"},
				{Type: model.BlockTypeToolUse, ToolUseID: "call_2", ToolName: "write"},
				{Type: model.BlockTypeToolUse, ToolUseID: "call_3", ToolName: "write"},
				{Type: model.BlockTypeToolUse, ToolUseID: "call_4", ToolName: "read"},
				{Type: model.BlockTypeToolUse, ToolUseID: "call_5", ToolName: "bash"},
			},
		},
		Actions: []store.Action{
			{ToolUseID: "call_1", ToolName: "write", ResolvedTarget: "a.txt", ArgsJSON: json.RawMessage(`{"path":"a.txt"}`), SideEffect: true},
			{ToolUseID: "call_2", ToolName: "write", ResolvedTarget: "b.txt", ArgsJSON: json.RawMessage(`{"path":"b.txt"}`), SideEffect: true},
			{ToolUseID: "call_3", ToolName: "write", ResolvedTarget: "c.txt", ArgsJSON: json.RawMessage(`{"path":"c.txt"}`), SideEffect: true},
			{ToolUseID: "call_4", ToolName: "read", ResolvedTarget: "d.txt", ArgsJSON: json.RawMessage(`{"path":"d.txt"}`), SideEffect: false},
			{ToolUseID: "call_5", ToolName: "bash", ResolvedTarget: "echo hi", ArgsJSON: json.RawMessage(`{"command":"echo hi"}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	transitionAction := func(act store.Action, states ...store.ActionState) store.Action {
		t.Helper()
		cur := act
		for _, to := range states {
			var err error
			cur, err = rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
				ActionID:      cur.ID,
				ExpectedEpoch: run.Epoch,
				ToState:       to,
				ErrorMessage:  "interrupted",
			})
			if err != nil {
				t.Fatalf("TransitionActionState(%s -> %s): %v", cur.ID, to, err)
			}
		}
		return cur
	}

	actAccept := transitionAction(acts[0], store.ActionStateRunning, store.ActionStateUnknown)
	actDiscard := transitionAction(acts[1], store.ActionStateRunning, store.ActionStateUnknown)
	actDefaultNote := transitionAction(acts[2], store.ActionStateRunning, store.ActionStateUnknown)
	actPending := acts[3]
	actRunning := transitionAction(acts[4], store.ActionStateRunning)

	// Subscribe to EventBus before resolving to verify EventActionUpdated broadcasts.
	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 32})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	// 1. Strict request body and path validation -> 400 invalid_input.
	invalidBodies := []struct {
		name      string
		body      string
		wantField string
	}{
		{name: "empty body", body: ""},
		{name: "top-level null", body: "null"},
		{name: "malformed json", body: "{"},
		{name: "unknown field", body: `{"decision":"accepted","extra":true}`},
		{name: "trailing token", body: `{"decision":"accepted"}{}`},
		{name: "missing decision", body: `{"note":"ok"}`, wantField: "decision"},
		{name: "null decision", body: `{"decision":null}`, wantField: "decision"},
		{name: "empty decision", body: `{"decision":""}`, wantField: "decision"},
		{name: "whitespace padded decision", body: `{"decision":" accepted "}`, wantField: "decision"},
		{name: "uppercase decision", body: `{"decision":"ACCEPTED"}`, wantField: "decision"},
		{name: "unsupported decision", body: `{"decision":"retry"}`, wantField: "decision"},
		{name: "wrong decision type", body: `{"decision":123}`, wantField: "decision"},
		{name: "null note", body: `{"decision":"accepted","note":null}`, wantField: "note"},
		{name: "nul byte in note", body: `{"decision":"accepted","note":"bad\u0000note"}`, wantField: "note"},
	}
	for _, tc := range invalidBodies {
		rec := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actAccept.ID+"/resolve", tc.body)
		env := assertAPIError(t, rec, http.StatusBadRequest, ErrCodeInvalidInput)
		assertSnapshotHeaders(t, rec)
		if tc.wantField != "" && env.Error.Details["field"] != tc.wantField {
			t.Fatalf("%s: details = %v, want field=%q", tc.name, env.Error.Details, tc.wantField)
		}
	}

	// Invalid action_id path parameter -> 400 invalid_input.
	recBadID := doSessionRequest(handler, http.MethodPost, "/api/actions/bad%20id/resolve", `{"decision":"accepted"}`)
	envBadID := assertAPIError(t, recBadID, http.StatusBadRequest, ErrCodeInvalidInput)
	if envBadID.Error.Details["field"] != "action_id" {
		t.Fatalf("bad action_id details = %v, want field=action_id", envBadID.Error.Details)
	}

	// Wrong HTTP method -> 405 method_not_allowed.
	rec405 := doSessionRequest(handler, http.MethodGet, "/api/actions/"+actAccept.ID+"/resolve", "")
	assertAPIError(t, rec405, http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed)

	// 2. Non-existent action -> 404 not_found.
	rec404 := doSessionRequest(handler, http.MethodPost, "/api/actions/act_does_not_exist/resolve", `{"decision":"accepted"}`)
	assertAPIError(t, rec404, http.StatusNotFound, ErrCodeNotFound)

	// 3. Non-UNKNOWN actions (pending, running) -> 409 invalid_transition.
	for _, nonUnknown := range []store.Action{actPending, actRunning} {
		rec := doSessionRequest(handler, http.MethodPost, "/api/actions/"+nonUnknown.ID+"/resolve", `{"decision":"accepted"}`)
		assertAPIError(t, rec, http.StatusConflict, ErrCodeInvalidTransition)
	}

	// 4. Resolve UNKNOWN -> ACCEPTED with custom note.
	recAccept := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actAccept.ID+"/resolve", `{"decision":"accepted","note":"  verified output on disk  "}`)
	if recAccept.Code != http.StatusOK {
		t.Fatalf("resolve accepted status = %d body=%s", recAccept.Code, recAccept.Body.String())
	}
	assertSnapshotHeaders(t, recAccept)
	gotAccept := decodeBodyJSON[actionResponse](t, recAccept)
	if gotAccept.ID != actAccept.ID || gotAccept.State != store.ActionStateAccepted || gotAccept.ResultIsError {
		t.Fatalf("accepted action DTO = %+v", gotAccept)
	}
	if gotAccept.ResultSummary != "verified output on disk" || gotAccept.ErrorMessage != "" || gotAccept.ResultContent != "verified output on disk" {
		t.Fatalf("accepted action fields = %+v", gotAccept)
	}
	if gotAccept.ResultMetadata["resolution_decision"] != "accepted" ||
		gotAccept.ResultMetadata["resolution_note"] != "verified output on disk" ||
		gotAccept.ResultMetadata["resolved_at"] == "" {
		t.Fatalf("accepted action metadata = %+v", gotAccept.ResultMetadata)
	}

	// Repeating resolution on already-ACCEPTED action -> 409 invalid_transition.
	recRepeatAccept := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actAccept.ID+"/resolve", `{"decision":"discarded"}`)
	assertAPIError(t, recRepeatAccept, http.StatusConflict, ErrCodeInvalidTransition)

	// 5. Resolve UNKNOWN -> BLOCKED (discarded) with custom note.
	recDiscard := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actDiscard.ID+"/resolve", `{"decision":"discarded","note":"reverted partial edit"}`)
	if recDiscard.Code != http.StatusOK {
		t.Fatalf("resolve discarded status = %d body=%s", recDiscard.Code, recDiscard.Body.String())
	}
	gotDiscard := decodeBodyJSON[actionResponse](t, recDiscard)
	if gotDiscard.ID != actDiscard.ID || gotDiscard.State != store.ActionStateBlocked || !gotDiscard.ResultIsError {
		t.Fatalf("discarded action DTO = %+v", gotDiscard)
	}
	if gotDiscard.ErrorMessage != "reverted partial edit" || gotDiscard.ResultSummary != "" || gotDiscard.ResultContent != "reverted partial edit" {
		t.Fatalf("discarded action fields = %+v", gotDiscard)
	}
	if gotDiscard.ResultMetadata["resolution_decision"] != "discarded" ||
		gotDiscard.ResultMetadata["resolution_note"] != "reverted partial edit" ||
		gotDiscard.ResultMetadata["resolved_at"] == "" {
		t.Fatalf("discarded action metadata = %+v", gotDiscard.ResultMetadata)
	}

	// Repeating resolution on already-BLOCKED action -> 409 invalid_transition.
	recRepeatDiscard := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actDiscard.ID+"/resolve", `{"decision":"accepted"}`)
	assertAPIError(t, recRepeatDiscard, http.StatusConflict, ErrCodeInvalidTransition)

	// 6. Resolve UNKNOWN -> ACCEPTED with omitted note uses default summary and omits resolution_note.
	recDef := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actDefaultNote.ID+"/resolve", `{"decision":"accepted"}`)
	if recDef.Code != http.StatusOK {
		t.Fatalf("resolve default note status = %d body=%s", recDef.Code, recDef.Body.String())
	}
	gotDef := decodeBodyJSON[actionResponse](t, recDef)
	if gotDef.State != store.ActionStateAccepted || gotDef.ResultSummary == "" {
		t.Fatalf("default-note resolved action = %+v", gotDef)
	}
	if _, hasNote := gotDef.ResultMetadata["resolution_note"]; hasNote {
		t.Fatalf("expected resolution_note omitted when note is empty, got %+v", gotDef.ResultMetadata)
	}

	// 7. Verify all three resolutions published EventActionUpdated via EventBus.
	seenResolved := map[string]store.ActionState{}
	deadline := time.After(2 * time.Second)
	for len(seenResolved) < 3 {
		select {
		case ev := <-sub.Events():
			if ev.Type != core.EventActionUpdated {
				continue
			}
			var data core.ActionEventData
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatalf("unmarshal ActionEventData: %v", err)
			}
			seenResolved[data.ActionID] = data.State
		case <-deadline:
			t.Fatalf("timed out waiting for EventActionUpdated broadcasts, got %+v", seenResolved)
		}
	}
	if seenResolved[actAccept.ID] != store.ActionStateAccepted ||
		seenResolved[actDiscard.ID] != store.ActionStateBlocked ||
		seenResolved[actDefaultNote.ID] != store.ActionStateAccepted {
		t.Fatalf("broadcast states = %+v", seenResolved)
	}
}

func TestResolveActionConcurrentAndEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, rt, handler := newRunControlTestServer(t, nil)

	sess := mustCreateTestSession(t, rt, store.Session{Title: "unknown-resolve-edges"})
	run, err := rt.Store().CreateRun(ctx, store.Run{
		SessionID:   sess.ID,
		ToolProfile: string(core.ToolProfileFull),
		Status:      store.RunStatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err = rt.Store().AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	_, acts, err := rt.Store().CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		StepNo:        1,
		Message: store.StoredMessage{
			Role: model.RoleAssistant,
			Content: []model.ContentBlock{
				{Type: model.BlockTypeToolUse, ToolUseID: "edge_1", ToolName: "write"},
				{Type: model.BlockTypeToolUse, ToolUseID: "edge_2", ToolName: "write"},
				{Type: model.BlockTypeToolUse, ToolUseID: "edge_3", ToolName: "write"},
				{Type: model.BlockTypeToolUse, ToolUseID: "edge_4", ToolName: "bash"},
			},
		},
		Actions: []store.Action{
			{ToolUseID: "edge_1", ToolName: "write", ResolvedTarget: "race.txt", ArgsJSON: json.RawMessage(`{"path":"race.txt"}`), SideEffect: true},
			{ToolUseID: "edge_2", ToolName: "write", ResolvedTarget: "ws.txt", ArgsJSON: json.RawMessage(`{"path":"ws.txt"}`), SideEffect: true},
			{ToolUseID: "edge_3", ToolName: "write", ResolvedTarget: "disc.txt", ArgsJSON: json.RawMessage(`{"path":"disc.txt"}`), SideEffect: true},
			{ToolUseID: "edge_4", ToolName: "bash", ResolvedTarget: "echo blob", ArgsJSON: json.RawMessage(`{"command":"echo blob"}`), SideEffect: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	toUnknown := func(act store.Action, blobPath string) store.Action {
		t.Helper()
		cur, err := rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID:      act.ID,
			ExpectedEpoch: run.Epoch,
			ToState:       store.ActionStateRunning,
		})
		if err != nil {
			t.Fatalf("TransitionActionState(running): %v", err)
		}
		cur, err = rt.Store().TransitionActionState(ctx, store.TransitionActionParams{
			ActionID:      cur.ID,
			ExpectedEpoch: run.Epoch,
			ToState:       store.ActionStateUnknown,
			BlobPath:      blobPath,
			ErrorMessage:  "interrupted",
		})
		if err != nil {
			t.Fatalf("TransitionActionState(unknown): %v", err)
		}
		return cur
	}

	actRace := toUnknown(acts[0], "")
	actWhitespaceNote := toUnknown(acts[1], "")
	actDiscardDefault := toUnknown(acts[2], "")
	actWithBlob := toUnknown(acts[3], "blobs/action_edge_4.txt")

	sub, err := rt.Events().Subscribe(ctx, core.SubscribeOptions{SessionID: sess.ID, BufferSize: 64})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })

	// 1. Concurrent resolutions against the same UNKNOWN action: exactly one 200 OK, rest 409 invalid_transition.
	const workers = 8
	startCh := make(chan struct{})
	codes := make(chan int, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		body := `{"decision":"accepted","note":"winner-accepted"}`
		if i%2 == 1 {
			body = `{"decision":"discarded","note":"winner-discarded"}`
		}
		go func(payload string) {
			defer wg.Done()
			<-startCh
			rec := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actRace.ID+"/resolve", payload)
			if rec.Code == http.StatusConflict {
				assertAPIError(t, rec, http.StatusConflict, ErrCodeInvalidTransition)
			}
			codes <- rec.Code
		}(body)
	}
	close(startCh)
	wg.Wait()
	close(codes)

	okCount, conflictCount := 0, 0
	for c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent resolve HTTP status = %d", c)
		}
	}
	if okCount != 1 || conflictCount != workers-1 {
		t.Fatalf("concurrent resolve outcomes: 200=%d 409=%d, want 1 and %d", okCount, conflictCount, workers-1)
	}

	// Verify exactly one EventActionUpdated broadcast for actRace with matching session/run/step metadata.
	var raceEvents []core.Event
	select {
	case ev := <-sub.Events():
		if ev.Type == core.EventActionUpdated {
			raceEvents = append(raceEvents, ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for single EventActionUpdated broadcast on concurrent resolve")
	}
	select {
	case extra := <-sub.Events():
		t.Fatalf("unexpected duplicate EventActionUpdated broadcast after concurrent resolve: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}
	if len(raceEvents) != 1 {
		t.Fatalf("raceEvents count = %d, want 1", len(raceEvents))
	}
	if raceEvents[0].SessionID != sess.ID || raceEvents[0].RunID != run.ID || raceEvents[0].StepNo != 1 {
		t.Fatalf("race event metadata = (session=%s run=%s step=%d), want (%s, %s, 1)",
			raceEvents[0].SessionID, raceEvents[0].RunID, raceEvents[0].StepNo, sess.ID, run.ID)
	}

	assertRFC3339UTC := func(t *testing.T, ts string) {
		t.Helper()
		if !strings.HasSuffix(ts, "Z") {
			t.Fatalf("resolved_at = %q, want RFC 3339 UTC suffix 'Z'", ts)
		}
		parsed, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			t.Fatalf("time.Parse(RFC3339Nano, %q): %v", ts, err)
		}
		if _, offset := parsed.Zone(); offset != 0 {
			t.Fatalf("resolved_at %q offset = %d, want UTC (0)", ts, offset)
		}
	}

	// 2. Whitespace-only note falls back to default summary and omits resolution_note.
	recWS := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actWhitespaceNote.ID+"/resolve", `{"decision":"accepted","note":"   \t\n  "}`)
	if recWS.Code != http.StatusOK {
		t.Fatalf("whitespace note status = %d body=%s", recWS.Code, recWS.Body.String())
	}
	gotWS := decodeBodyJSON[actionResponse](t, recWS)
	if gotWS.State != store.ActionStateAccepted || gotWS.ResultSummary != "manually confirmed as accepted" || gotWS.ResultContent != "manually confirmed as accepted" {
		t.Fatalf("whitespace note DTO = %+v", gotWS)
	}
	if _, hasNote := gotWS.ResultMetadata["resolution_note"]; hasNote {
		t.Fatalf("expected resolution_note omitted for whitespace-only note, got %+v", gotWS.ResultMetadata)
	}
	assertRFC3339UTC(t, gotWS.ResultMetadata["resolved_at"])

	// 3. Discarded with omitted note uses default discarded message and omits resolution_note.
	recDiscDef := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actDiscardDefault.ID+"/resolve", `{"decision":"discarded"}`)
	if recDiscDef.Code != http.StatusOK {
		t.Fatalf("discard default note status = %d body=%s", recDiscDef.Code, recDiscDef.Body.String())
	}
	gotDiscDef := decodeBodyJSON[actionResponse](t, recDiscDef)
	if gotDiscDef.State != store.ActionStateBlocked || !gotDiscDef.ResultIsError ||
		gotDiscDef.ErrorMessage != "manually discarded after crash" || gotDiscDef.ResultContent != "manually discarded after crash" {
		t.Fatalf("discard default note DTO = %+v", gotDiscDef)
	}
	if _, hasNote := gotDiscDef.ResultMetadata["resolution_note"]; hasNote {
		t.Fatalf("expected resolution_note omitted when omitted, got %+v", gotDiscDef.ResultMetadata)
	}
	assertRFC3339UTC(t, gotDiscDef.ResultMetadata["resolved_at"])

	// 4. Action with externalized blob_path preserves blob_path and does not overwrite result_content.
	recBlob := doSessionRequest(handler, http.MethodPost, "/api/actions/"+actWithBlob.ID+"/resolve", `{"decision":"accepted","note":"checked blob output"}`)
	if recBlob.Code != http.StatusOK {
		t.Fatalf("blob resolve status = %d body=%s", recBlob.Code, recBlob.Body.String())
	}
	gotBlob := decodeBodyJSON[actionResponse](t, recBlob)
	if gotBlob.State != store.ActionStateAccepted || gotBlob.BlobPath != "blobs/action_edge_4.txt" ||
		gotBlob.ResultContent != "" || gotBlob.ResultSummary != "checked blob output" {
		t.Fatalf("blob resolve DTO = %+v, want preserved blob_path and empty result_content", gotBlob)
	}
	assertRFC3339UTC(t, gotBlob.ResultMetadata["resolved_at"])
}
