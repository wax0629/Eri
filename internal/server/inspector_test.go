package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

func float64Ptr(v float64) *float64 { return &v }

func insertUsageMessage(
	t *testing.T, st *store.Store, sessionID, provider, modelName string,
	usage *model.Usage, cost model.Cost, metadata json.RawMessage, createdAt time.Time,
) store.StoredMessage {
	t.Helper()
	msg, err := st.AppendMessage(context.Background(), store.StoredMessage{
		SessionID: sessionID, Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ok"}},
		Provider: provider, WireAPI: model.WireAPIOpenAICompletions, Model: modelName,
		StopReason: model.StopReasonStop, Usage: usage, Cost: cost, Metadata: metadata,
	})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if !createdAt.IsZero() {
		// messages has an immutability trigger on UPDATE; temporarily drop it in test setup to backdate created_at.
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DROP TRIGGER IF EXISTS trg_messages_immutable`, nil},
			{`UPDATE messages SET created_at = ? WHERE id = ?`, []any{createdAt.UTC().Format(inspectorFixedRFC3339NanoUTC), msg.ID}},
			{`CREATE TRIGGER trg_messages_immutable BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'messages are immutable'); END`, nil},
		} {
			if _, err := st.DB().Exec(q.sql, q.args...); err != nil {
				t.Fatalf("backdate message: %v", err)
			}
		}
	}
	return msg
}

func TestInspectorUsageEndpoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newContextTelemetryFixture(t)

	projA, _ := f.st.CreateProject(ctx, store.Project{Name: "proj-a"})
	projB, _ := f.st.CreateProject(ctx, store.Project{Name: "proj-b"})
	sessA1, _ := f.st.CreateSession(ctx, store.Session{ProjectID: projA.ID, Title: "a1"})
	sessA2, _ := f.st.CreateSession(ctx, store.Session{ProjectID: projA.ID, Title: "a2"})
	sessB1, _ := f.st.CreateSession(ctx, store.Session{ProjectID: projB.ID, Title: "b1"})
	emptySess, _ := f.st.CreateSession(ctx, store.Session{ProjectID: projB.ID, Title: "empty"})

	now := time.Now().UTC()
	todayTs := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), 0, 0, time.UTC)
	threeDaysAgo, tenDaysAgo := now.Add(-3*24*time.Hour), now.Add(-10*24*time.Hour)

	insertUsageMessage(t, f.st, sessA1.ID, "anthropic", "claude-sonnet-4-5",
		&model.Usage{UncachedInputTokens: 1000, CacheReadTokens: 2000, CacheWriteTokens: 500, OutputTokens: 400, ReasoningTokens: 100, HasCacheBreakdown: true},
		model.Cost{CostUSD: float64Ptr(0.0125), Status: model.CostStatusExact}, nil, todayTs)
	insertUsageMessage(t, f.st, sessA1.ID, "openai", "gpt-5",
		&model.Usage{UncachedInputTokens: 600, OutputTokens: 200, ReasoningTokens: 50},
		model.Cost{Status: model.CostStatusUnknown}, nil, threeDaysAgo)
	insertUsageMessage(t, f.st, sessA2.ID, "openai", "gpt-5",
		&model.Usage{UncachedInputTokens: 300, OutputTokens: 100},
		model.Cost{CostUSD: float64Ptr(0.005), Status: model.CostStatusEstimated}, json.RawMessage(`{"purpose":"handoff"}`), tenDaysAgo)
	insertUsageMessage(t, f.st, sessB1.ID, "google", "gemini-2.5-pro",
		&model.Usage{UncachedInputTokens: 500, OutputTokens: 250},
		model.Cost{CostUSD: float64Ptr(0.003), Status: model.CostStatusExact}, nil, todayTs)

	compMetaWithUsage, _ := json.Marshal(map[string]any{
		"trigger": "manual",
		"usage":   model.Usage{UncachedInputTokens: 400, OutputTokens: 80},
		"cost":    model.Cost{CostUSD: float64Ptr(0.002), Status: model.CostStatusEstimated},
	})
	_, _ = f.eng.RecordCompaction(ctx, ctxmod.CompactionRecord{
		SessionID: sessA1.ID, UpToSeq: 2, SummaryText: "summary-1", SummaryTokens: 80, BudgetTokens: 500, SourceEstimatedTokens: 1000,
		Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5", Metadata: compMetaWithUsage, CreatedAt: todayTs,
	})
	_, _ = f.eng.RecordCompaction(ctx, ctxmod.CompactionRecord{
		SessionID: sessA1.ID, UpToSeq: 3, SummaryText: "summary-2", SummaryTokens: 60, BudgetTokens: 500, SourceEstimatedTokens: 800,
		Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5", Metadata: json.RawMessage(`{"trigger":"auto"}`), CreatedAt: todayTs,
	})
	_, _ = f.rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: sessA1.ID, Purpose: "main", Provider: "anthropic", Model: "claude-sonnet-4-5",
		URL: "https://api.anthropic.com/v1/messages", Body: []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`),
	})

	t.Run("session_scope_defaults_and_invariant6_unknown_cost_separation", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/api/telemetry/usage?session_id="+sessA1.ID, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out inspectorUsageResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Scope != inspectorScopeSession || out.SessionID != sessA1.ID || out.ProjectID != "" || out.Window != inspectorWindowAll ||
			out.TotalCalls != 3 || out.ExactCostCalls != 1 || out.EstimatedCostCalls != 1 || out.UnknownCostCalls != 1 ||
			math.Abs(out.KnownCostUSD-0.0145) > 1e-9 || !out.Storage.DetailCaptureEnabled || out.Storage.TotalCalls != 1 {
			t.Fatalf("unexpected usage summary: %+v", out)
		}
		if out.Usage.UncachedInputTokens != 2000 || out.Usage.CacheReadTokens != 2000 || out.Usage.CacheWriteTokens != 500 ||
			out.Usage.OutputTokens != 680 || out.Usage.ReasoningTokens != 150 || !out.Usage.HasCacheBreakdown {
			t.Fatalf("unexpected 5-bucket usage: %+v", out.Usage)
		}
		if len(out.ByPurpose) != 2 || out.ByPurpose[0].Purpose != "main" || out.ByPurpose[0].Calls != 2 ||
			out.ByPurpose[1].Purpose != "compaction" || out.ByPurpose[1].Calls != 1 || out.ByPurpose[1].Usage.HasCacheBreakdown {
			t.Fatalf("unexpected by_purpose: %+v", out.ByPurpose)
		}
		if len(out.ByModel) != 2 || out.ByModel[0].Provider != "anthropic" || out.ByModel[0].Calls != 2 ||
			out.ByModel[1].Provider != "openai" || out.ByModel[1].UnknownCostCalls != 1 || out.ByModel[1].KnownCostUSD != 0 {
			t.Fatalf("unexpected by_model: %+v", out.ByModel)
		}
	})

	t.Run("project_global_scopes_and_time_windows", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			query     string
			wantScope string
			wantCalls int64
			wantKnown float64
		}{
			{"project_all", "?project_id=" + projA.ID + "&window=all", inspectorScopeProject, 4, 0.0195},
			{"project_7d", "?scope=project&project_id=" + projA.ID + "&window=7d", inspectorScopeProject, 3, 0.0145},
			{"project_today", "?scope=project&project_id=" + projA.ID + "&window=today", inspectorScopeProject, 2, 0.0145},
			{"global_all", "", inspectorScopeGlobal, 5, 0.0225},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := f.do(t, http.MethodGet, "/api/telemetry/usage"+tc.query, "")
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var out inspectorUsageResponse
				_ = json.Unmarshal(rec.Body.Bytes(), &out)
				if out.Scope != tc.wantScope || out.TotalCalls != tc.wantCalls || math.Abs(out.KnownCostUSD-tc.wantKnown) > 1e-9 {
					t.Fatalf("got %+v, want scope=%s calls=%d known=%v", out, tc.wantScope, tc.wantCalls, tc.wantKnown)
				}
			})
		}
	})

	t.Run("empty_session_and_absent_context_compactions_table", func(t *testing.T) {
		rec := f.do(t, http.MethodGet, "/api/telemetry/usage?session_id="+emptySess.ID, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"by_purpose":[]`) || !strings.Contains(rec.Body.String(), `"by_model":[]`) {
			t.Fatalf("unexpected empty response: status=%d body=%s", rec.Code, rec.Body.String())
		}

		home := t.TempDir()
		st, _ := store.Open(filepath.Join(home, "state.db"))
		t.Cleanup(func() { _ = st.Close() })
		recMod, _ := telemetry.NewRecorder(st)
		rt, _ := core.New(core.WithHome(home), core.WithStore(st), telemetry.ModuleOption(recMod))
		t.Cleanup(func() { _ = rt.Close() })
		srv, _ := New(rt, WithTelemetry(recMod))
		sess, _ := st.CreateSession(ctx, store.Session{Title: "no-ctx"})
		insertUsageMessage(t, st, sess.ID, "openai", "gpt-5",
			&model.Usage{UncachedInputTokens: 100, OutputTokens: 20}, model.Cost{Status: model.CostStatusUnknown}, nil, time.Time{})
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/telemetry/usage?session_id="+sess.ID, http.NoBody))
		var out inspectorUsageResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if rr.Code != http.StatusOK || out.TotalCalls != 1 || out.UnknownCostCalls != 1 || out.Usage.HasCacheBreakdown {
			t.Fatalf("unexpected response without context table: status=%d out=%+v", rr.Code, out)
		}
	})

	t.Run("validation_and_error_branches", func(t *testing.T) {
		for _, tc := range []struct {
			name, query, wantCode string
			wantStatus            int
		}{
			{"invalid_scope", "?scope=workspace", ErrCodeInvalidInput, http.StatusBadRequest},
			{"invalid_window", "?window=30d", ErrCodeInvalidInput, http.StatusBadRequest},
			{"session_scope_missing_id", "?scope=session", ErrCodeInvalidInput, http.StatusBadRequest},
			{"project_scope_missing_id", "?scope=project", ErrCodeInvalidInput, http.StatusBadRequest},
			{"mutually_exclusive_ids", "?session_id=" + sessA1.ID + "&project_id=" + projA.ID, ErrCodeInvalidInput, http.StatusBadRequest},
			{"global_with_session_id", "?scope=global&session_id=" + sessA1.ID, ErrCodeInvalidInput, http.StatusBadRequest},
			{"global_with_project_id", "?scope=global&project_id=" + projA.ID, ErrCodeInvalidInput, http.StatusBadRequest},
			{"repeated_scope", "?scope=global&scope=global", ErrCodeInvalidInput, http.StatusBadRequest},
			{"missing_session", "?session_id=ses_000000000000000000000000", ErrCodeNotFound, http.StatusNotFound},
			{"missing_project", "?project_id=prj_000000000000000000000000", ErrCodeNotFound, http.StatusNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertAPIError(t, f.do(t, http.MethodGet, "/api/telemetry/usage"+tc.query, ""), tc.wantStatus, tc.wantCode)
			})
		}
	})
}

func TestInspectorCallsListDetailAndRawEndpoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newContextTelemetryFixture(t)

	secret := "sk-live-secret-token-999999"
	body1 := []byte(`{"model":"claude-sonnet-4-5","system":"sys prompt","messages":[{"role":"user","content":"call 1 payload"}]}`)
	body2 := []byte(`{"model":"claude-sonnet-4-5","system":"sys prompt","messages":[{"role":"user","content":"call 1 payload"},{"role":"user","content":"call 2 unique"}]}`)
	body3 := []byte(`{"model":"gpt-5","messages":[{"role":"user","content":"other session secret=` + secret + `"}]}`)

	r1, err := f.rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_a", RunID: "run_1", StepNo: 1, Purpose: "main",
		Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5",
		URL: "https://api.anthropic.com/v1/messages", Headers: telemetry.HeadersFromMap(map[string]string{"x-api-key": secret}),
		Body: body1, Secrets: []string{secret},
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := f.rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_a", RunID: "run_1", StepNo: 2, Purpose: "compaction",
		Provider: "anthropic", WireAPI: model.WireAPIAnthropicMessages, Model: "claude-sonnet-4-5",
		URL: "https://api.anthropic.com/v1/messages", Body: body2,
	})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := f.rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_b", RunID: "run_2", StepNo: 1, Purpose: "main",
		Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, Model: "gpt-5",
		URL: "https://api.openai.com/v1/chat/completions", Body: body3, Secrets: []string{secret},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("list_calls_pagination_and_filters", func(t *testing.T) {
		var page1, page2, filtered inspectorCallsResponse
		rec := f.do(t, http.MethodGet, "/api/telemetry/calls?limit=2", "")
		_ = json.Unmarshal(rec.Body.Bytes(), &page1)
		if rec.Code != http.StatusOK || !page1.DetailCaptureEnabled || !page1.HasMore || page1.NextBeforeCaptureSeq == nil ||
			len(page1.Items) != 2 || page1.Items[0].ID != r3.CallID || page1.Items[1].ID != r2.CallID {
			t.Fatalf("unexpected page1: status=%d out=%+v", rec.Code, page1)
		}

		rec2 := f.do(t, http.MethodGet, "/api/telemetry/calls?limit=2&before_capture_seq="+strconv.FormatInt(*page1.NextBeforeCaptureSeq, 10), "")
		_ = json.Unmarshal(rec2.Body.Bytes(), &page2)
		if rec2.Code != http.StatusOK || page2.HasMore || page2.NextBeforeCaptureSeq != nil || len(page2.Items) != 1 || page2.Items[0].ID != r1.CallID {
			t.Fatalf("unexpected page2: %+v", page2)
		}

		recFiltered := f.do(t, http.MethodGet, "/api/telemetry/calls?session_id=ses_a&run_id=run_1&step_no=2&purpose=compaction&provider=anthropic&model=claude-sonnet-4-5", "")
		_ = json.Unmarshal(recFiltered.Body.Bytes(), &filtered)
		if len(filtered.Items) != 1 || filtered.Items[0].ID != r2.CallID {
			t.Fatalf("unexpected filtered calls: %+v", filtered)
		}

		recEmpty := f.do(t, http.MethodGet, "/api/telemetry/calls?session_id=ses_none", "")
		if !strings.Contains(recEmpty.Body.String(), `"items":[]`) {
			t.Fatalf("expected non-null empty items array, got %s", recEmpty.Body.String())
		}
	})

	t.Run("detail_raw_request_and_cross_call_chunk_isolation", func(t *testing.T) {
		var detail inspectorCallDetailResponse
		detailRec := f.do(t, http.MethodGet, "/api/telemetry/calls/"+r1.CallID, "")
		_ = json.Unmarshal(detailRec.Body.Bytes(), &detail)
		if detailRec.Code != http.StatusOK || detail.Call.ID != r1.CallID || detail.Manifest.CallID != r1.CallID || len(detail.Manifest.Blocks) == 0 {
			t.Fatalf("unexpected detail: status=%d out=%+v", detailRec.Code, detail)
		}

		var rawReq inspectorRawRequestResponse
		rawReqRec := f.do(t, http.MethodGet, "/api/telemetry/calls/"+r1.CallID+"/raw", "")
		_ = json.Unmarshal(rawReqRec.Body.Bytes(), &rawReq)
		if rawReqRec.Code != http.StatusOK || rawReq.Mode != inspectorRawModeRequest || rawReq.CallID != r1.CallID ||
			rawReq.BodyText != string(body1) || rawReq.Headers.Get("X-Api-Key") != telemetry.RedactedValue ||
			strings.Contains(rawReqRec.Body.String(), secret) || len(rawReq.RedactionNotes) == 0 {
			t.Fatalf("unexpected raw request: %+v", rawReq)
		}

		blk := detail.Manifest.Blocks[0]
		var rawChunk inspectorRawChunkResponse
		rawChunkRec := f.do(t, http.MethodGet, "/api/telemetry/calls/"+r1.CallID+"/raw?chunk_hash="+blk.ContentHash, "")
		_ = json.Unmarshal(rawChunkRec.Body.Bytes(), &rawChunk)
		if rawChunkRec.Code != http.StatusOK || rawChunk.Mode != inspectorRawModeChunk || rawChunk.CallID != r1.CallID ||
			rawChunk.ChunkHash != blk.ContentHash || rawChunk.ByteSize != blk.ByteSize || rawChunk.BodyText == "" {
			t.Fatalf("unexpected raw chunk: %+v", rawChunk)
		}

		m3, err := f.rec.GetContextManifest(ctx, r3.CallID)
		if err != nil {
			t.Fatal(err)
		}
		var foreignHash string
		for _, b := range m3.Blocks {
			if !slices.ContainsFunc(detail.Manifest.Blocks, func(mb telemetry.ManifestBlock) bool { return mb.ContentHash == b.ContentHash }) {
				foreignHash = b.ContentHash
				break
			}
		}
		if foreignHash == "" {
			t.Fatal("expected at least one chunk unique to r3")
		}
		assertAPIError(t, f.do(t, http.MethodGet, "/api/telemetry/calls/"+r1.CallID+"/raw?chunk_hash="+foreignHash, ""), http.StatusNotFound, ErrCodeNotFound)
	})

	t.Run("error_branches_and_closed_recorder", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, wantCode string
			wantStatus           int
		}{
			{"negative_step_no", "/api/telemetry/calls?step_no=-1", ErrCodeInvalidInput, http.StatusBadRequest},
			{"zero_before_cursor", "/api/telemetry/calls?before_capture_seq=0", ErrCodeInvalidInput, http.StatusBadRequest},
			{"limit_zero", "/api/telemetry/calls?limit=0", ErrCodeInvalidInput, http.StatusBadRequest},
			{"limit_over_max", "/api/telemetry/calls?limit=201", ErrCodeInvalidInput, http.StatusBadRequest},
			{"repeated_limit", "/api/telemetry/calls?limit=1&limit=2", ErrCodeInvalidInput, http.StatusBadRequest},
			{"missing_call_detail", "/api/telemetry/calls/wcl_000000000000000000000000", ErrCodeNotFound, http.StatusNotFound},
			{"missing_call_raw", "/api/telemetry/calls/wcl_000000000000000000000000/raw", ErrCodeNotFound, http.StatusNotFound},
			{"empty_chunk_hash", "/api/telemetry/calls/" + r1.CallID + "/raw?chunk_hash=", ErrCodeInvalidInput, http.StatusBadRequest},
			{"uppercase_chunk_hash", "/api/telemetry/calls/" + r1.CallID + "/raw?chunk_hash=" + strings.Repeat("A", 64), ErrCodeInvalidInput, http.StatusBadRequest},
			{"short_chunk_hash", "/api/telemetry/calls/" + r1.CallID + "/raw?chunk_hash=deadbeef", ErrCodeInvalidInput, http.StatusBadRequest},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertAPIError(t, f.do(t, http.MethodGet, tc.path, ""), tc.wantStatus, tc.wantCode)
			})
		}

		_ = f.rec.Close(ctx)
		for _, path := range []string{
			"/api/telemetry/usage",
			"/api/telemetry/calls",
			"/api/telemetry/calls/" + r1.CallID,
			"/api/telemetry/calls/" + r1.CallID + "/raw",
		} {
			assertAPIError(t, f.do(t, http.MethodGet, path, ""), http.StatusServiceUnavailable, ErrCodeRuntimeClosed)
		}
	})
}
