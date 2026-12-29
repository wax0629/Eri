package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/wax0629/eri/pkg/modules/telemetry"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type ctxTelemetryFixture struct {
	rt      *core.Runtime
	st      *store.Store
	ws      *workspace.Manager
	eng     *ctxmod.Engine
	rec     *telemetry.Recorder
	replay  *model.ReplayProvider
	handler http.Handler
}

type blockingProvider struct {
	entered      chan struct{}
	release      chan struct{}
	turn         model.ReplayTurn
	summaryCalls atomic.Int32
}

func (p *blockingProvider) Name() string { return "mock" }

func (p *blockingProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	if req != nil {
		if purpose := req.Metadata[model.MetadataKeyPurpose]; purpose == string(model.UsagePurposeCompaction) || purpose == string(ctxmod.UsagePurposeHandoff) {
			p.summaryCalls.Add(1)
		}
	}
	select {
	case p.entered <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.turn.Err != nil {
		return nil, p.turn.Err
	}
	ch := make(chan model.StreamEvent, len(p.turn.Events))
	for _, ev := range p.turn.Events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func newContextTelemetryFixtureWithProvider(t *testing.T, prov model.Provider, replay *model.ReplayProvider) *ctxTelemetryFixture {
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
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("telemetry.NewRecorder: %v", err)
	}
	spec := model.ModelSpec{Provider: "mock", Model: "m1", WireAPI: model.WireAPIOpenAICompletions, ContextWindow: 32000, MaxOutput: 4096}
	spec2 := model.ModelSpec{Provider: "mock", Model: "m2", WireAPI: model.WireAPIOpenAICompletions, ContextWindow: 64000, MaxOutput: 4096}
	rt, err := core.New(
		core.WithHome(home), core.WithStore(st), core.WithProvider("mock", prov),
		core.WithModelSpec("mock/m1", spec), core.WithModelSpec("mock/m2", spec2), core.WithDefaultModel("mock/m1"),
		core.WithPollInterval(5*time.Millisecond),
		workspace.ModuleOption(ws), ctxmod.ModuleOption(eng), telemetry.ModuleOption(rec),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if err := rt.Models().UpsertProvider("mock", model.ProviderConfig{
		Name: "Mock", WireAPI: model.WireAPIOpenAICompletions, BaseURL: "http://127.0.0.1:1/v1",
		Models: []model.ModelConfig{{ID: "m1", ContextWindow: 32000, MaxOutput: 4096}, {ID: "m2", ContextWindow: 64000, MaxOutput: 4096}},
	}); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	srv, err := New(rt, WithWorkspace(ws), WithContext(eng), WithTelemetry(rec))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return &ctxTelemetryFixture{rt: rt, st: st, ws: ws, eng: eng, rec: rec, replay: replay, handler: srv.Handler()}
}

func newContextTelemetryFixture(t *testing.T, turns ...model.ReplayTurn) *ctxTelemetryFixture {
	t.Helper()
	replay := model.NewReplayProvider(turns)
	return newContextTelemetryFixtureWithProvider(t, replay, replay)
}

func (f *ctxTelemetryFixture) do(t *testing.T, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, http.NoBody)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	if rec.Header().Get(SnapshotSeqHeader) == "" || rec.Header().Get(EventInstanceHeader) == "" {
		t.Fatalf("%s %s missing snapshot watermark headers", method, path)
	}
	return rec
}

func (f *ctxTelemetryFixture) seedCompactableSession(t *testing.T, projectID string) store.Session {
	t.Helper()
	ctx := context.Background()
	sess, err := f.st.CreateSession(ctx, store.Session{
		ProjectID: projectID, Title: "src", ActiveModel: "mock/m1", ThinkingLevel: model.ThinkingLevelHigh,
		Metadata: json.RawMessage(`{"big_id":9007199254740993}`),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := range 6 {
		userText := "user turn " + strings.Repeat("context-detail-line-0123456789abcdef\n", 80)
		asstText := "assistant reply " + strings.Repeat("reply-detail-line-0123456789abcdef\n", 60)
		if i == 5 {
			userText, asstText = "final short user", "final short reply"
		}
		if _, err := f.st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: userText}},
		}); err != nil {
			t.Fatalf("AppendMessage user: %v", err)
		}
		if _, err := f.st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: asstText}}, StopReason: model.StopReasonStop,
		}); err != nil {
			t.Fatalf("AppendMessage assistant: %v", err)
		}
	}
	return sess
}

func replayTextTurn(text string, inTok, outTok int64) model.ReplayTurn {
	var usage *model.Usage
	if inTok > 0 || outTok > 0 {
		usage = &model.Usage{UncachedInputTokens: inTok, OutputTokens: outTok}
	}
	return model.ReplayTurn{Events: []model.StreamEvent{
		{Type: model.StreamEventTextDelta, Delta: text},
		{Type: model.StreamEventDone, StopReason: model.StopReasonStop, Usage: usage},
	}}
}

func TestContextAndTelemetryOptionalMounting(t *testing.T) {
	t.Parallel()
	srv, rt := newTestServer(t)
	if _, err := New(rt, WithContext(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("WithContext(nil) = %v, want ErrInvalidConfig", err)
	}
	if _, err := New(rt, WithTelemetry(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("WithTelemetry(nil) = %v, want ErrInvalidConfig", err)
	}
	h := srv.Handler()
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/sessions/ses_1/compact", `{}`},
		{http.MethodPost, "/api/sessions/ses_1/handoff", `{}`},
		{http.MethodGet, "/api/telemetry/settings", ""},
		{http.MethodPatch, "/api/telemetry/settings", `{"detail_capture_enabled":false}`},
		{http.MethodGet, "/api/telemetry/usage", ""},
		{http.MethodGet, "/api/telemetry/calls", ""},
		{http.MethodGet, "/api/telemetry/calls/wcl_0123456789abcdef01234567", ""},
		{http.MethodGet, "/api/telemetry/calls/wcl_0123456789abcdef01234567/raw", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assertAPIError(t, rec, http.StatusNotFound, ErrCodeNotFound)
	}
}

func TestCompactSessionEndpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newContextTelemetryFixture(t,
		replayTextTurn("## 1. Goal\nCompact summary.", 2000, 120),
		replayTextTurn("## 1. Goal\nCompact nil usage.", 0, 0),
		model.ReplayTurn{Err: model.ErrProviderRateLimited},
	)
	emptySess, _ := f.st.CreateSession(ctx, store.Session{Title: "empty", ActiveModel: "mock/m1"})
	sess := f.seedCompactableSession(t, "")
	nilUsageSess := f.seedCompactableSession(t, "")
	busySess, _ := f.st.CreateSession(ctx, store.Session{Title: "busy", ActiveModel: "mock/m1"})
	_, _ = f.st.CreateRun(ctx, store.Run{SessionID: busySess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusRunning})
	queuedSess := f.seedCompactableSession(t, "")
	_, _, _ = f.st.EnqueueEvent(ctx, store.InboxEvent{IdempotencyKey: "k-queued", SessionID: queuedSess.ID, Type: core.InboxEventTypeUserMessage, Payload: json.RawMessage(`{"text":"hi"}`)})

	t.Run("nothing_to_compact on empty session with empty body", func(t *testing.T) {
		rec := f.do(t, http.MethodPost, "/api/sessions/"+emptySess.ID+"/compact", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out compactNoopResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Compacted || out.Reason != ctxmod.ReasonNothingToCompact || len(f.replay.Calls()) != 0 {
			t.Fatalf("unexpected response=%+v calls=%d err=%v", out, len(f.replay.Calls()), err)
		}
	})

	t.Run("successful manual compact with instructions", func(t *testing.T) {
		rec := f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/compact", `{"instructions":"focus on constraints"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out compactSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if !out.Compacted || out.Compaction == nil || out.Compaction.UpToSeq <= 0 || out.AfterTokens >= out.BeforeTokens || out.Usage == nil || out.Cost == nil || out.Cost.Status != model.CostStatusUnknown || out.Cost.CostUSD != nil {
			t.Fatalf("unexpected compact response: %+v", out)
		}
	})

	t.Run("explicit null usage when provider omits usage", func(t *testing.T) {
		rec := f.do(t, http.MethodPost, "/api/sessions/"+nilUsageSess.ID+"/compact", `{}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || string(raw["usage"]) != "null" {
			t.Fatalf("expected explicit usage:null, got body=%s err=%v", rec.Body.String(), err)
		}
	})

	t.Run("error branches", func(t *testing.T) {
		for _, tc := range []struct {
			name, id, body string
			headers        []string
			wantStatus     int
			wantCode       string
		}{
			{"active_run", busySess.ID, `{}`, nil, http.StatusConflict, ErrCodeConflict},
			{"pending_inbox_unpaused", queuedSess.ID, `{}`, nil, http.StatusConflict, ErrCodeConflict},
			{"missing_session", "ses_missing", `{}`, nil, http.StatusNotFound, ErrCodeNotFound},
			{"null_instructions", sess.ID, `{"instructions":null}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
			{"unknown_field", sess.ID, `{"extra":1}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
			{"top_level_null", sess.ID, `null`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
			{"cross_site_csrf", sess.ID, `{}`, []string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden, ErrCodeForbidden},
			{"wrong_content_type", sess.ID, `{}`, []string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+tc.id+"/compact", tc.body, tc.headers...), tc.wantStatus, tc.wantCode)
			})
		}
		t.Run("provider_rate_limited", func(t *testing.T) {
			s429 := f.seedCompactableSession(t, "")
			assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+s429.ID+"/compact", `{}`), http.StatusTooManyRequests, ErrCodeRateLimited)
		})
	})
}

func TestHandoffForkAndMetadataProtectionEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newContextTelemetryFixture(t,
		replayTextTurn("## 1. Goal\nHandoff brief.", 1500, 180),
		model.ReplayTurn{Events: []model.StreamEvent{{Type: model.StreamEventTextDelta, Delta: "cut"}, {Type: model.StreamEventDone, StopReason: model.StopReasonLength}}},
		model.ReplayTurn{Err: model.ErrProviderRateLimited},
		model.ReplayTurn{Err: model.ErrAuthNotConfigured},
	)
	proj, _ := f.st.CreateProject(ctx, store.Project{Name: "p1"})
	workDir := t.TempDir()
	sess := f.seedCompactableSession(t, proj.ID)
	_, _ = f.ws.BindSessionDir(ctx, sess.ID, workDir)

	var childID string
	t.Run("handoff creates child preserving workspace, precision, and events", func(t *testing.T) {
		sub, err := f.rt.Events().Subscribe(ctx, core.SubscribeOptions{BufferSize: 32})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sub.Close() }()

		rec := f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff",
			`{"title":"next-session","active_model":"m2","thinking_level":"low","instructions":"keep ids"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("handoff status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out handoffSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		childID = out.Session.ID
		if childID == "" || out.Session.ParentSessionID != sess.ID || out.Session.ForkedUpToSeq != 0 ||
			out.Session.ProjectID != proj.ID || out.Session.Title != "next-session" ||
			out.Session.ActiveModel != "mock/m2" || out.Session.ThinkingLevel != model.ThinkingLevelLow ||
			!strings.Contains(out.HandoffSummary, "Handoff brief.") || out.Usage == nil || out.Cost == nil || out.Cost.Status != model.CostStatusUnknown || out.Cost.CostUSD != nil {
			t.Fatalf("unexpected handoff response: %+v", out)
		}
		if !strings.Contains(string(out.Session.Metadata), `"big_id":9007199254740993`) {
			t.Fatalf("lost big_id precision in handoff metadata: %s", string(out.Session.Metadata))
		}
		msgs, err := f.st.ListMessages(ctx, childID)
		if err != nil || len(msgs) != 1 || msgs[0].Role != model.RoleUser || !core.IsSyntheticMessage(msgs[0].Metadata) || core.MessageSource(msgs[0].Metadata) != "handoff" {
			t.Fatalf("handoff first message = %+v, err=%v", msgs, err)
		}
		childWS, err := f.ws.InspectSessionWorkspace(ctx, childID)
		if err != nil || !childWS.Bound || !childWS.Dedicated || childWS.RootPath != workDir {
			t.Fatalf("handoff child workspace = %+v, err=%v", childWS, err)
		}
		var sawSession, sawMsg bool
		for range 2 {
			ev := <-sub.Events()
			sawSession = sawSession || ev.Type == core.EventSessionUpdated
			sawMsg = sawMsg || ev.Type == core.EventMessageAppended
		}
		if !sawSession || !sawMsg {
			t.Fatalf("expected session.updated and message.appended, got session=%v msg=%v", sawSession, sawMsg)
		}
	})

	t.Run("server-managed handoff metadata keys are protected on create and patch", func(t *testing.T) {
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions", `{"metadata":{"handoff_parent_session_id":"ses_1"}}`), http.StatusBadRequest, ErrCodeInvalidInput)
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions", `{"metadata":{"handoff_up_to_seq":99}}`), http.StatusBadRequest, ErrCodeInvalidInput)

		rec := f.do(t, http.MethodPatch, "/api/sessions/"+childID, `{"version":1,"metadata":{"pinned":true}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch child status=%d body=%s", rec.Code, rec.Body.String())
		}
		var patched sessionResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &patched)
		if !strings.Contains(string(patched.Metadata), `"handoff_parent_session_id":"`+sess.ID+`"`) || !strings.Contains(string(patched.Metadata), `"pinned":true`) {
			t.Fatalf("expected reserved handoff keys preserved, got %s", string(patched.Metadata))
		}
		assertAPIError(t, f.do(t, http.MethodPatch, "/api/sessions/"+childID, `{"version":2,"metadata":{"handoff_up_to_seq":9999}}`), http.StatusBadRequest, ErrCodeInvalidInput)
		assertAPIError(t, f.do(t, http.MethodPatch, "/api/sessions/"+sess.ID, `{"version":1,"metadata":{"handoff_parent_session_id":"ses_x"}}`), http.StatusBadRequest, ErrCodeInvalidInput)
	})

	t.Run("truncated handoff summary maps to 502 while typed errors pass through", func(t *testing.T) {
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{}`), http.StatusBadGateway, ErrCodeUpstreamError)
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{}`), http.StatusTooManyRequests, ErrCodeRateLimited)
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{}`), http.StatusUnprocessableEntity, ErrCodeAuthNotConfigured)
		wrapped := mapHandoffBuildError(fmt.Errorf("handoff summary failed: %w", model.ErrProviderRateLimited))
		if got := mapDomainError(wrapped); got.Status != http.StatusTooManyRequests || got.Code != ErrCodeRateLimited {
			t.Fatalf("wrapped sentinel mapped to %+v, want 429 rate_limited", got)
		}
	})

	t.Run("missing dedicated workspace fails fast with 422 before calling provider", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "gone")
		_ = os.MkdirAll(missingDir, 0o750)
		missSess := f.seedCompactableSession(t, "")
		_, _ = f.ws.BindSessionDir(ctx, missSess.ID, missingDir)
		_ = os.RemoveAll(missingDir)
		callsBefore := len(f.replay.Calls())
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+missSess.ID+"/handoff", ""), http.StatusUnprocessableEntity, ErrCodeDedicatedWorkspaceMissing)
		if len(f.replay.Calls()) != callsBefore {
			t.Fatalf("missing dedicated workspace should not invoke LLM")
		}
	})

	t.Run("empty session and invalid inputs", func(t *testing.T) {
		emptySess, _ := f.st.CreateSession(ctx, store.Session{Title: "empty", ActiveModel: "mock/m1"})
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+emptySess.ID+"/handoff", `{}`), http.StatusBadRequest, ErrCodeInvalidInput)
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{"thinking_level":"bogus"}`), http.StatusBadRequest, ErrCodeInvalidInput)
		assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{"title":null}`), http.StatusBadRequest, ErrCodeInvalidInput)
	})

	t.Run("cross-compaction fork only copies compactions up to boundary", func(t *testing.T) {
		_, _ = f.eng.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: sess.ID, UpToSeq: 4, SummaryText: "c1", SummaryTokens: 5, BudgetTokens: 50, SourceEstimatedTokens: 100})
		_, _ = f.eng.RecordCompaction(ctx, ctxmod.CompactionRecord{SessionID: sess.ID, UpToSeq: 10, SummaryText: "c2", SummaryTokens: 5, BudgetTokens: 50, SourceEstimatedTokens: 200})
		forkRec := f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/fork", `{"up_to_seq":6}`)
		if forkRec.Code != http.StatusCreated {
			t.Fatalf("fork status=%d body=%s", forkRec.Code, forkRec.Body.String())
		}
		var forked sessionResponse
		_ = json.Unmarshal(forkRec.Body.Bytes(), &forked)
		childComps, err := f.eng.ListCompactions(ctx, forked.ID)
		if err != nil || len(childComps) != 1 || childComps[0].SummaryText != "c1" {
			t.Fatalf("cross-compaction fork copied %+v (err=%v), want only c1", childComps, err)
		}
	})
}

func TestSessionMaintenanceConcurrencyAndDeletedSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	prov := &blockingProvider{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
		turn:    replayTextTurn("## 1. Goal\nSummary.", 1000, 100),
	}
	f := newContextTelemetryFixtureWithProvider(t, prov, nil)
	sess := f.seedCompactableSession(t, "")

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{}`)
	}()
	<-prov.entered

	assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/handoff", `{}`), http.StatusConflict, ErrCodeConflict)
	assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/compact", `{}`), http.StatusConflict, ErrCodeConflict)
	assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/messages", `{"idempotency_key":"k1","text":"hi"}`), http.StatusConflict, ErrCodeConflict)
	assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/steer", `{"idempotency_key":"k2","text":"hi"}`), http.StatusConflict, ErrCodeConflict)
	assertAPIError(t, f.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/resume", ``), http.StatusConflict, ErrCodeConflict)

	if err := f.st.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	close(prov.release)
	assertAPIError(t, <-done, http.StatusNotFound, ErrCodeNotFound)

	t.Run("compact rejects during live worker claim boundary after send message", func(t *testing.T) {
		liveProv := &blockingProvider{
			entered: make(chan struct{}, 2),
			release: make(chan struct{}),
			turn:    replayTextTurn("ok", 10, 5),
		}
		live := newContextTelemetryFixtureWithProvider(t, liveProv, nil)
		defer close(liveProv.release)
		if err := live.rt.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		liveSess := live.seedCompactableSession(t, "")
		sendRec := live.do(t, http.MethodPost, "/api/sessions/"+liveSess.ID+"/messages", `{"idempotency_key":"k-live","text":"run"}`)
		if sendRec.Code != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", sendRec.Code, sendRec.Body.String())
		}
		assertAPIError(t, live.do(t, http.MethodPost, "/api/sessions/"+liveSess.ID+"/compact", `{}`), http.StatusConflict, ErrCodeConflict)
		<-liveProv.entered
		assertAPIError(t, live.do(t, http.MethodPost, "/api/sessions/"+liveSess.ID+"/compact", `{}`), http.StatusConflict, ErrCodeConflict)
		if liveProv.summaryCalls.Load() != 0 {
			t.Fatalf("unexpected compaction calls during active run: %d", liveProv.summaryCalls.Load())
		}
	})
}

func TestTelemetrySettingsEndpoints(t *testing.T) {
	t.Parallel()
	f := newContextTelemetryFixture(t)

	check := func(method, body string, want bool) {
		t.Helper()
		rec := f.do(t, method, "/api/telemetry/settings", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", method, rec.Code, rec.Body.String())
		}
		var out telemetrySettingsPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.DetailCaptureEnabled != want {
			t.Fatalf("%s payload=%+v want=%v err=%v", method, out, want, err)
		}
	}

	check(http.MethodGet, "", true)
	check(http.MethodPatch, `{"detail_capture_enabled":false}`, false)
	check(http.MethodGet, "", false)
	check(http.MethodPatch, `{"detail_capture_enabled":true}`, true)

	for _, tc := range []struct {
		name, method, body string
		headers            []string
		wantStatus         int
		wantCode           string
	}{
		{"empty_body", http.MethodPatch, "", nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"missing_field", http.MethodPatch, `{}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"null_field", http.MethodPatch, `{"detail_capture_enabled":null}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"wrong_type", http.MethodPatch, `{"detail_capture_enabled":"false"}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"unknown_field", http.MethodPatch, `{"detail_capture_enabled":false,"x":1}`, nil, http.StatusBadRequest, ErrCodeInvalidInput},
		{"method_not_allowed", http.MethodPost, `{"detail_capture_enabled":false}`, nil, http.StatusMethodNotAllowed, ErrCodeMethodNotAllowed},
		{"cross_site_csrf", http.MethodPatch, `{"detail_capture_enabled":false}`, []string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden, ErrCodeForbidden},
		{"wrong_content_type", http.MethodPatch, `{"detail_capture_enabled":false}`, []string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType, ErrCodeUnsupportedMediaType},
		{"too_large", http.MethodPatch, `{"detail_capture_enabled":false,"pad":"` + string(bytes.Repeat([]byte("a"), int(MaxJSONBodyBytes))) + `"}`, nil, http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertAPIError(t, f.do(t, tc.method, "/api/telemetry/settings", tc.body, tc.headers...), tc.wantStatus, tc.wantCode)
		})
	}

	_ = f.rec.Close(context.Background())
	assertAPIError(t, f.do(t, http.MethodGet, "/api/telemetry/settings", ""), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
	assertAPIError(t, f.do(t, http.MethodPatch, "/api/telemetry/settings", `{"detail_capture_enabled":false}`), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
}
