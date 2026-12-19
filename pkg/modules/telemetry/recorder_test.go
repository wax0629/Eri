package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

type staticAuth struct {
	authType string
	header   string
	value    string
}

func (a staticAuth) Type() string { return a.authType }
func (a staticAuth) Apply(_ context.Context, req *http.Request) error {
	req.Header.Set(a.header, a.value)
	return nil
}
func (a staticAuth) Refresh(context.Context) error { return nil }

func TestFourWireProtocols_ByteExactReconstructionAgainstMockUpstream(t *testing.T) {
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	type capturedHTTP struct {
		mu      sync.Mutex
		method  string
		url     string
		headers http.Header
		body    []byte
	}

	newUpstream := func(t *testing.T, ssePayload string) (*httptest.Server, *capturedHTTP) {
		t.Helper()
		capReq := &capturedHTTP{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			capReq.mu.Lock()
			capReq.method = r.Method
			capReq.url = "http://" + r.Host + r.URL.RequestURI()
			capReq.headers = r.Header.Clone()
			capReq.body = bytes.Clone(raw)
			capReq.mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ssePayload)
		}))
		t.Cleanup(srv.Close)
		return srv, capReq
	}

	commonTools := []model.ToolDefinition{
		{
			Name:        "read",
			Description: "Read a file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		},
		{
			Name:        "write",
			Description: "Write a file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}`),
		},
	}
	commonMessages := []model.Message{
		{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Prior anchored summary"}}},
		{Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Understood, continuing."}}},
		{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Inspect main.go"}}},
		{Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Reading main.go next."}}},
		{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Dynamic tail cwd=/repo"}}},
	}

	cases := []struct {
		name           string
		wireAPI        model.WireAPI
		providerName   string
		modelID        string
		ssePayload     string
		auth           staticAuth
		secretVal      string
		summaryIndexes []int
		tailIndexes    []int
		buildProvider  func(baseURL string, auth model.AuthProvider) model.Provider
	}{
		{
			name:         "anthropic_messages",
			wireAPI:      model.WireAPIAnthropicMessages,
			providerName: "anthropic",
			modelID:      "claude-sonnet-4-5",
			ssePayload: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			auth:           staticAuth{authType: "api_key", header: "x-api-key", value: "sk-ant-wire-test-secret-111"},
			secretVal:      "sk-ant-wire-test-secret-111",
			summaryIndexes: []int{0},
			tailIndexes:    []int{4},
			buildProvider: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewAnthropicMessagesProvider(
					model.WithAnthropicBaseURL(baseURL),
					model.WithAnthropicAuth(auth),
				)
			},
		},
		{
			name:           "openai_completions",
			wireAPI:        model.WireAPIOpenAICompletions,
			providerName:   "openai",
			modelID:        "gpt-4o",
			ssePayload:     "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			auth:           staticAuth{authType: "bearer", header: "Authorization", value: "Bearer sk-openai-wire-test-secret-222"},
			secretVal:      "sk-openai-wire-test-secret-222",
			summaryIndexes: []int{1}, // index 0 is system message
			tailIndexes:    []int{5},
			buildProvider: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
					Name:    "openai",
					BaseURL: baseURL,
					Auth:    auth,
				})
			},
		},
		{
			name:           "openai_responses",
			wireAPI:        model.WireAPIOpenAIResponses,
			providerName:   "openai-responses",
			modelID:        "o3-mini",
			ssePayload:     "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n",
			auth:           staticAuth{authType: "bearer", header: "Authorization", value: "Bearer sk-resp-wire-test-secret-333"},
			secretVal:      "sk-resp-wire-test-secret-333",
			summaryIndexes: []int{0},
			tailIndexes:    []int{4},
			buildProvider: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewOpenAIResponsesProvider(
					model.WithOpenAIResponsesBaseURL(baseURL),
					model.WithOpenAIResponsesAuth(auth),
				)
			},
		},
		{
			name:           "google_gemini",
			wireAPI:        model.WireAPIGoogleGemini,
			providerName:   "google",
			modelID:        "gemini-2.5-pro",
			ssePayload:     "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			auth:           staticAuth{authType: "api_key", header: "x-goog-api-key", value: "AIzaSyGeminiWireTestSecret44444444"},
			secretVal:      "AIzaSyGeminiWireTestSecret44444444",
			summaryIndexes: []int{0},
			tailIndexes:    []int{4},
			buildProvider: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewGeminiProvider(
					model.WithGeminiBaseURL(baseURL),
					model.WithGeminiAuth(auth),
				)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, capReq := newUpstream(t, tc.ssePayload)
			prov := tc.buildProvider(srv.URL, tc.auth)
			ch, err := prov.Stream(context.Background(), &model.GenerateRequest{
				Model: model.ModelSpec{
					Provider:      tc.providerName,
					Model:         tc.modelID,
					WireAPI:       tc.wireAPI,
					SupportsTools: true,
				},
				System:   "Static Layer 1 system instructions for " + tc.name,
				Messages: commonMessages,
				Tools:    commonTools,
			})
			if err != nil {
				t.Fatalf("Provider.Stream: %v", err)
			}
			for range ch {
			}

			capReq.mu.Lock()
			method := capReq.method
			reqURL := capReq.url
			reqHeaders := capReq.headers.Clone()
			reqBody := bytes.Clone(capReq.body)
			capReq.mu.Unlock()

			if len(reqBody) == 0 {
				t.Fatalf("mock upstream captured empty body")
			}

			res, err := rec.RecordWireCall(context.Background(), telemetry.WireCallInput{
				SessionID: "ses_" + tc.name,
				RunID:     "run_" + tc.name,
				StepNo:    1,
				Purpose:   string(model.UsagePurposeMain),
				Attempt:   1,
				Provider:  tc.providerName,
				WireAPI:   tc.wireAPI,
				Model:     tc.modelID,
				Method:    method,
				URL:       reqURL,
				Headers:   reqHeaders,
				Body:      reqBody,
				LayerHints: &telemetry.LayerHints{
					SummaryIndexes:     tc.summaryIndexes,
					DynamicTailIndexes: tc.tailIndexes,
				},
			})
			if err != nil {
				t.Fatalf("RecordWireCall: %v", err)
			}

			reconstructed, err := rec.ReconstructWireCall(context.Background(), res.CallID)
			if err != nil {
				t.Fatalf("ReconstructWireCall: %v", err)
			}

			// Exact byte-for-byte parity with the actual HTTP body received by mock upstream!
			if !bytes.Equal(reconstructed.Body, reqBody) {
				t.Fatalf("reconstructed body mismatch:\ngot:  %s\nwant: %s", reconstructed.Body, reqBody)
			}

			// Auth header must be redacted and plaintext secret never present.
			gotAuth := reconstructed.Headers.Get(tc.auth.header)
			if gotAuth != telemetry.RedactedValue {
				t.Fatalf("header %s = %q, want %q", tc.auth.header, gotAuth, telemetry.RedactedValue)
			}
			if strings.Contains(reconstructed.URL, tc.secretVal) || bytes.Contains(reconstructed.Body, []byte(tc.secretVal)) {
				t.Fatalf("plaintext secret leaked in reconstructed call")
			}

			// Verify ContextManifest decomposed system, tools (2), summary, message, dynamic_tail.
			kindCounts := make(map[telemetry.BlockKind]int)
			for _, blk := range reconstructed.Manifest.Blocks {
				kindCounts[blk.Kind]++
				if blk.ContentHash == "" || len(blk.ContentHash) != 64 {
					t.Fatalf("invalid block hash: %+v", blk)
				}
				if blk.EstimatedTokens <= 0 && blk.ByteSize > 0 {
					t.Fatalf("expected positive token estimate for non-empty block: %+v", blk)
				}
				if blk.TokenSource != telemetry.TokenSourceLocalEstimate {
					t.Fatalf("TokenSource = %q, want %q", blk.TokenSource, telemetry.TokenSourceLocalEstimate)
				}
			}
			if kindCounts[telemetry.BlockKindSystem] < 1 {
				t.Fatalf("expected >=1 system block, got %+v", kindCounts)
			}
			if kindCounts[telemetry.BlockKindTool] != 2 {
				t.Fatalf("expected 2 tool blocks, got %d (%+v)", kindCounts[telemetry.BlockKindTool], reconstructed.Manifest.Blocks)
			}
			if kindCounts[telemetry.BlockKindSummary] != 1 {
				t.Fatalf("expected 1 summary block, got %d", kindCounts[telemetry.BlockKindSummary])
			}
			if kindCounts[telemetry.BlockKindDynamicTail] != 1 {
				t.Fatalf("expected 1 dynamic_tail block, got %d", kindCounts[telemetry.BlockKindDynamicTail])
			}
		})
	}
}

func TestDeduplicationRetriesCompactionModelSwitchAndSnapshotImmutability(t *testing.T) {
	st := openTestStore(t)
	baseTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	tick := 0
	rec, err := telemetry.NewRecorder(st, telemetry.WithClock(func() time.Time {
		tick++
		return baseTime.Add(time.Duration(tick) * time.Second)
	}))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	ctx := context.Background()
	step1Body := []byte(`{"model":"claude-sonnet-4-5","system":"Static Layer 1 instructions v1","messages":[{"role":"user","content":"Step 1 prompt"}],"tools":[{"name":"read","input_schema":{"type":"object"}}],"max_tokens":4096,"stream":true}`)
	step1OrigCopy := bytes.Clone(step1Body)

	// Step 1: all chunks are new.
	r1, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_multi",
		RunID:     "run_1",
		StepNo:    1,
		Purpose:   string(model.UsagePurposeMain),
		Attempt:   1,
		Provider:  "anthropic",
		WireAPI:   model.WireAPIAnthropicMessages,
		Model:     "claude-sonnet-4-5",
		URL:       "https://api.anthropic.com/v1/messages",
		Headers:   telemetry.HeadersFromMap(map[string]string{"x-api-key": "sk-ant-12345678", "anthropic-version": "2023-06-01"}),
		Body:      step1Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 1: %v", err)
	}
	if r1.ReusedBlocks != 0 || r1.NewBlocks != r1.TotalBlocks {
		t.Fatalf("step 1 dedup = reused:%d new:%d total:%d, want 0 reused", r1.ReusedBlocks, r1.NewBlocks, r1.TotalBlocks)
	}

	// Mutating caller buffer after RecordWireCall must never contaminate persisted snapshot.
	copy(step1Body, bytes.Repeat([]byte("X"), len(step1Body)))

	// Step 2: reuses system, tool, msg0, model, max_tokens, stream; only appends msg1 + msg2.
	step2Body := []byte(`{"model":"claude-sonnet-4-5","system":"Static Layer 1 instructions v1","messages":[{"role":"user","content":"Step 1 prompt"},{"role":"assistant","content":"Calling read"},{"role":"user","content":"File content v1"}],"tools":[{"name":"read","input_schema":{"type":"object"}}],"max_tokens":4096,"stream":true}`)
	r2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_multi",
		RunID:     "run_1",
		StepNo:    2,
		Purpose:   string(model.UsagePurposeMain),
		Attempt:   1,
		Provider:  "anthropic",
		WireAPI:   model.WireAPIAnthropicMessages,
		Model:     "claude-sonnet-4-5",
		URL:       "https://api.anthropic.com/v1/messages",
		Body:      step2Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 2: %v", err)
	}
	if r2.ReusedBlocks != r1.TotalBlocks || r2.NewBlocks != 2 {
		t.Fatalf("step 2 dedup = reused:%d new:%d total:%d, want reused=%d new=2", r2.ReusedBlocks, r2.NewBlocks, r2.TotalBlocks, r1.TotalBlocks)
	}

	// Step 2 Retry (attempt=2): 100% chunk reuse, 0 new chunks written!
	r2Retry, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_multi",
		RunID:     "run_1",
		StepNo:    2,
		Purpose:   string(model.UsagePurposeMain),
		Attempt:   2,
		Provider:  "anthropic",
		WireAPI:   model.WireAPIAnthropicMessages,
		Model:     "claude-sonnet-4-5",
		URL:       "https://api.anthropic.com/v1/messages",
		Body:      step2Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 2 retry: %v", err)
	}
	if r2Retry.NewBlocks != 0 || r2Retry.ReusedBlocks != r2Retry.TotalBlocks {
		t.Fatalf("step 2 retry dedup = reused:%d new:%d total:%d, want 100%% reuse", r2Retry.ReusedBlocks, r2Retry.NewBlocks, r2Retry.TotalBlocks)
	}

	retryManifest, err := rec.GetContextManifest(ctx, r2Retry.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest retry: %v", err)
	}
	if !retryManifest.RequestDiff.IsRetry || retryManifest.RequestDiff.PreviousCallID != r2.CallID {
		t.Fatalf("retry RequestDiff = %+v, want IsRetry=true PreviousCallID=%s", retryManifest.RequestDiff, r2.CallID)
	}

	// Compaction call (purpose="compaction") + subsequent model switch & system/file update.
	compBody := []byte(`{"model":"claude-sonnet-4-5","system":"Compaction summarizer","messages":[{"role":"user","content":"Summarize history"}],"max_tokens":2048,"stream":true}`)
	rComp, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_multi",
		RunID:     "run_1",
		StepNo:    2,
		Purpose:   string(model.UsagePurposeCompaction),
		Attempt:   1,
		Provider:  "anthropic",
		WireAPI:   model.WireAPIAnthropicMessages,
		Model:     "claude-sonnet-4-5",
		URL:       "https://api.anthropic.com/v1/messages",
		Body:      compBody,
	})
	if err != nil {
		t.Fatalf("RecordWireCall compaction: %v", err)
	}

	// Step 3: model switch + modified system prompt + modified file content in message.
	step3Body := []byte(`{"model":"claude-opus-4-1","system":"Static Layer 1 instructions v2 (memory updated)","messages":[{"role":"user","content":"Step 1 prompt"},{"role":"assistant","content":"Calling read"},{"role":"user","content":"File content v2 (edited on disk)"}],"tools":[{"name":"read","input_schema":{"type":"object"}}],"max_tokens":8192,"stream":true}`)
	r3, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_multi",
		RunID:     "run_1",
		StepNo:    3,
		Purpose:   string(model.UsagePurposeMain),
		Attempt:   1,
		Provider:  "anthropic",
		WireAPI:   model.WireAPIAnthropicMessages,
		Model:     "claude-opus-4-1",
		URL:       "https://api.anthropic.com/v1/messages",
		Body:      step3Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 3: %v", err)
	}

	m3, err := rec.GetContextManifest(ctx, r3.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest step 3: %v", err)
	}
	if !m3.RequestDiff.ChangedModel {
		t.Fatalf("expected ChangedModel=true on step 3, got %+v", m3.RequestDiff)
	}
	if ch, ok := m3.RequestDiff.ParamChanges["max_tokens"]; !ok || ch.From != "2048" || ch.To != "8192" {
		t.Fatalf("ParamChanges[max_tokens] = %+v, want 2048 -> 8192", ch)
	}
	// Verify system slot version incremented when content changed.
	var sysVer int
	for _, blk := range m3.Blocks {
		if blk.FieldPath == "system" {
			sysVer = blk.Version
		}
	}
	if sysVer < 2 {
		t.Fatalf("expected system block version >= 2 after content change, got %d", sysVer)
	}

	// Historical snapshots (step 1, step 2, compaction) remain completely uncontaminated!
	rec1, err := rec.ReconstructWireCall(ctx, r1.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall step 1: %v", err)
	}
	if !bytes.Equal(rec1.Body, step1OrigCopy) {
		t.Fatalf("step 1 historical snapshot was contaminated:\ngot:  %s\nwant: %s", rec1.Body, step1OrigCopy)
	}
	rec2, err := rec.ReconstructWireCall(ctx, r2.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall step 2: %v", err)
	}
	if !bytes.Equal(rec2.Body, step2Body) {
		t.Fatalf("step 2 historical snapshot was contaminated")
	}

	// Verify ListWireCalls filters (purpose, step_no, order).
	compCalls, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{
		SessionID: "ses_multi",
		Purpose:   string(model.UsagePurposeCompaction),
	})
	if err != nil {
		t.Fatalf("ListWireCalls compaction: %v", err)
	}
	if len(compCalls) != 1 || compCalls[0].ID != rComp.CallID {
		t.Fatalf("compaction calls = %+v, want [%s]", compCalls, rComp.CallID)
	}

	step2No := 2
	step2Calls, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{
		RunID:     "run_1",
		StepNo:    &step2No,
		OrderDesc: true,
	})
	if err != nil {
		t.Fatalf("ListWireCalls step 2: %v", err)
	}
	if len(step2Calls) != 3 || step2Calls[0].ID != rComp.CallID {
		t.Fatalf("step 2 calls desc = %d items (first=%v), want 3 with compaction first", len(step2Calls), step2Calls)
	}

	// Verify StorageStats deduplication metrics and GetChunk lookup.
	stats, err := rec.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats: %v", err)
	}
	if stats.TotalCalls != 5 || stats.UniqueChunks >= stats.TotalManifestBlocks || stats.TotalReusedBlocks == 0 || stats.TotalReusedBytes == 0 {
		t.Fatalf("unexpected StorageStats: %+v", stats)
	}

	chunk, err := rec.GetChunk(ctx, rec1.Manifest.Blocks[0].ContentHash)
	if err != nil {
		t.Fatalf("GetChunk: %v", err)
	}
	if chunk.SHA256 != rec1.Manifest.Blocks[0].ContentHash || chunk.ByteSize != rec1.Manifest.Blocks[0].ByteSize {
		t.Fatalf("GetChunk mismatch: %+v", chunk)
	}
}

func TestDetailCaptureToggle_U6IndependentPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath, store.WithMigration(telemetry.MigrationNamespace, telemetry.Migrations()))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	ctx := context.Background()

	// Default enabled (#7 U6).
	enabled, err := rec.DetailCaptureEnabled(ctx)
	if err != nil || !enabled {
		t.Fatalf("default DetailCaptureEnabled = (%v, %v), want (true, nil)", enabled, err)
	}

	// Create a core session to verify core history/recovery stays completely functional when capture is off.
	sess, err := st.CreateSession(ctx, store.Session{Title: "U6 Session"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Record one snapshot while enabled.
	r1, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: sess.ID,
		Model:     "gpt-4o",
		Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"before toggle off"}]}`),
	})
	if err != nil || r1.Skipped {
		t.Fatalf("RecordWireCall before disable = (%+v, %v)", r1, err)
	}

	// Disable detailed capture.
	if err := rec.SetDetailCaptureEnabled(ctx, false); err != nil {
		t.Fatalf("SetDetailCaptureEnabled(false): %v", err)
	}
	enabled, err = rec.DetailCaptureEnabled(ctx)
	if err != nil || enabled {
		t.Fatalf("DetailCaptureEnabled after disable = (%v, %v), want (false, nil)", enabled, err)
	}

	// Persist across a fresh Recorder instance on the same store.
	rec2, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder #2: %v", err)
	}
	enabled, err = rec2.DetailCaptureEnabled(ctx)
	if err != nil || enabled {
		t.Fatalf("restarted Recorder DetailCaptureEnabled = (%v, %v), want (false, nil)", enabled, err)
	}

	statsBefore, err := rec2.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats before disabled call: %v", err)
	}

	// RecordWireCall while disabled is a zero-side-effect no-op (no error, no new rows).
	skippedRes, err := rec2.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: sess.ID,
		Model:     "gpt-4o",
		Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"must not be stored"}]}`),
	})
	if err != nil {
		t.Fatalf("RecordWireCall while disabled returned error: %v", err)
	}
	if !skippedRes.Skipped || skippedRes.CallID != "" {
		t.Fatalf("RecordWireCall while disabled = %+v, want Skipped=true empty CallID", skippedRes)
	}

	statsAfter, err := rec2.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats after disabled call: %v", err)
	}
	if statsAfter.TotalCalls != statsBefore.TotalCalls ||
		statsAfter.UniqueChunks != statsBefore.UniqueChunks ||
		statsAfter.TotalManifestBlocks != statsBefore.TotalManifestBlocks {
		t.Fatalf("disabled capture mutated storage: before=%+v after=%+v", statsBefore, statsAfter)
	}

	// Historical snapshot remains fully readable while capture is off.
	reconstructed, err := rec2.ReconstructWireCall(ctx, r1.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall old snapshot while disabled: %v", err)
	}
	if !strings.Contains(string(reconstructed.Body), "before toggle off") {
		t.Fatalf("unexpected old snapshot body: %s", reconstructed.Body)
	}

	// Core session/message writes continue unaffected (#7 U6).
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: sess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{{Type: model.BlockTypeText, Text: "history still works"}},
	}); err != nil {
		t.Fatalf("core AppendMessage while telemetry disabled: %v", err)
	}

	// Re-enable and verify capture resumes cleanly.
	if err := rec2.SetDetailCaptureEnabled(ctx, true); err != nil {
		t.Fatalf("SetDetailCaptureEnabled(true): %v", err)
	}
	r2, err := rec2.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: sess.ID,
		Model:     "gpt-4o",
		Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"after toggle on"}]}`),
	})
	if err != nil || r2.Skipped || r2.CallID == "" {
		t.Fatalf("RecordWireCall after re-enable = (%+v, %v)", r2, err)
	}
}

func TestEdgeBodiesLargeBatchAndCorruptionDetection(t *testing.T) {
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	ctx := context.Background()

	// 1. Empty body.
	rEmpty, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{Method: http.MethodGet, URL: "https://example.com/health"})
	if err != nil {
		t.Fatalf("empty body RecordWireCall: %v", err)
	}
	emptyRec, err := rec.ReconstructWireCall(ctx, rEmpty.CallID)
	if err != nil || len(emptyRec.Body) != 0 {
		t.Fatalf("empty body reconstruct = (%q, %v)", emptyRec.Body, err)
	}

	// 2. Non-JSON raw body + CJK token estimation.
	rawText := []byte("plain non-json payload 中文内容测试")
	rRaw, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{Body: rawText})
	if err != nil {
		t.Fatalf("raw body RecordWireCall: %v", err)
	}
	rawRec, err := rec.ReconstructWireCall(ctx, rRaw.CallID)
	if err != nil || !bytes.Equal(rawRec.Body, rawText) || rawRec.Manifest.Blocks[0].Kind != telemetry.BlockKindRaw {
		t.Fatalf("raw body reconstruct failed: %+v, err=%v", rawRec, err)
	}
	if rawRec.Manifest.EstimatedInputTokens <= 6 {
		t.Fatalf("expected CJK-aware token estimate > 6, got %d", rawRec.Manifest.EstimatedInputTokens)
	}

	// 3. Pretty-printed JSON with empty arrays, array system blocks, and intra-call duplicate messages.
	prettyJSON := []byte("{\n  \"model\": \"claude-sonnet-4-5\",\n  \"system\": [\n    {\"type\": \"text\", \"text\": \"sys A\"},\n    {\"type\": \"text\", \"text\": \"sys B\"}\n  ],\n  \"tools\": [],\n  \"messages\": [\n    {\"role\": \"user\", \"content\": \"repeat\"},\n    {\"role\": \"user\", \"content\": \"repeat\"}\n  ]\n}\n")
	rPretty, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{Body: prettyJSON})
	if err != nil {
		t.Fatalf("pretty JSON RecordWireCall: %v", err)
	}
	if rPretty.ReusedBlocks < 1 {
		t.Fatalf("expected intra-call duplicate message to count as reused, got %+v", rPretty)
	}
	prettyRec, err := rec.ReconstructWireCall(ctx, rPretty.CallID)
	if err != nil || !bytes.Equal(prettyRec.Body, prettyJSON) {
		t.Fatalf("pretty JSON exact reconstruction mismatch:\ngot:  %q\nwant: %q\nerr: %v", prettyRec.Body, prettyJSON, err)
	}

	// 4. Large request with >250 blocks to exercise batched chunk existence queries (>200).
	msgs := make([]map[string]string, 260)
	for i := range msgs {
		msgs[i] = map[string]string{"role": "user", "content": fmt.Sprintf("turn-%03d", i)}
	}
	largeBody, err := json.Marshal(map[string]any{"model": "gpt-4o", "messages": msgs})
	if err != nil {
		t.Fatalf("marshal large body: %v", err)
	}
	rLarge1, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_large", Body: largeBody})
	if err != nil {
		t.Fatalf("large call 1: %v", err)
	}
	rLarge2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_large", Body: largeBody, Attempt: 2})
	if err != nil {
		t.Fatalf("large call 2: %v", err)
	}
	if rLarge2.ReusedBlocks != rLarge1.TotalBlocks || rLarge2.NewBlocks != 0 {
		t.Fatalf("large call 2 dedup = reused:%d new:%d, want all %d reused", rLarge2.ReusedBlocks, rLarge2.NewBlocks, rLarge1.TotalBlocks)
	}
	largeRec, err := rec.ReconstructWireCall(ctx, rLarge2.CallID)
	if err != nil || !bytes.Equal(largeRec.Body, largeBody) {
		t.Fatalf("large body reconstruct failed: err=%v len=%d/%d", err, len(largeRec.Body), len(largeBody))
	}

	// 5. Validation & NotFound errors.
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{StepNo: -1}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("negative step_no err = %v, want ErrInvalidInput", err)
	}
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{Attempt: -1}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("negative attempt err = %v, want ErrInvalidInput", err)
	}
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{ID: "bad-id"}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("invalid id err = %v, want ErrInvalidInput", err)
	}
	if _, err := rec.GetWireCall(ctx, "wcl_000000000000000000000000"); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("GetWireCall missing err = %v, want ErrNotFound", err)
	}
	if _, err := rec.GetChunk(ctx, "short"); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("GetChunk invalid hash err = %v, want ErrInvalidInput", err)
	}
	if _, err := rec.GetChunk(ctx, strings.Repeat("a", 64)); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("GetChunk missing err = %v, want ErrNotFound", err)
	}
	if _, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{Limit: telemetry.MaxListLimit + 1}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("ListWireCalls bad limit err = %v, want ErrInvalidInput", err)
	}

	// 6. Corruption detection: drop trigger in test DB and corrupt body_sha256 -> ErrCorruptSnapshot.
	if _, err := st.DB().Exec(`DROP TRIGGER trg_telemetry_wire_calls_immutable;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE telemetry_wire_calls SET body_sha256 = ? WHERE id = ?`, strings.Repeat("0", 64), rRaw.CallID); err != nil {
		t.Fatalf("corrupt body_sha256: %v", err)
	}
	if _, err := rec.ReconstructWireCall(ctx, rRaw.CallID); !errors.Is(err, telemetry.ErrCorruptSnapshot) {
		t.Fatalf("corrupted ReconstructWireCall err = %v, want ErrCorruptSnapshot", err)
	}
}

func TestRecorder_ConcurrentWritesReadsAndToggleRaceSafe(t *testing.T) {
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	ctx := context.Background()

	const workers = 8
	const perWorker = 10

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		recorded    = make(map[string][]byte)
		errCount    atomic.Int64
		firstErr    error
		firstErrMu  sync.Mutex
		recordError = func(err error) {
			errCount.Add(1)
			firstErrMu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			firstErrMu.Unlock()
		}
	)

	// Concurrent writers sharing system/tool chunks while concurrently reading & toggling.
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range perWorker {
				body := []byte(fmt.Sprintf(
					`{"model":"claude-sonnet-4-5","system":"shared concurrent system","tools":[{"name":"read"}],"messages":[{"role":"user","content":"shared prefix"},{"role":"user","content":"worker-%d-iter-%d"}]}`,
					workerID, i,
				))
				res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
					SessionID: fmt.Sprintf("ses_w%d", workerID%3),
					RunID:     fmt.Sprintf("run_w%d", workerID),
					StepNo:    i + 1,
					Attempt:   1,
					Provider:  "anthropic",
					WireAPI:   model.WireAPIAnthropicMessages,
					Model:     "claude-sonnet-4-5",
					Headers:   http.Header{"x-api-key": {"sk-ant-concurrent-secret-999"}},
					Body:      body,
				})
				if err != nil {
					recordError(fmt.Errorf("worker %d iter %d RecordWireCall: %w", workerID, i, err))
					return
				}
				if !res.Skipped {
					mu.Lock()
					recorded[res.CallID] = body
					mu.Unlock()
				}
			}
		}(w)
	}

	// Concurrent reader & stats checker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			if _, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{Limit: 20}); err != nil {
				recordError(fmt.Errorf("concurrent ListWireCalls: %w", err))
				return
			}
			if _, err := rec.StorageStats(ctx); err != nil {
				recordError(fmt.Errorf("concurrent StorageStats: %w", err))
				return
			}
		}
	}()

	// Concurrent toggle flipper (ends re-enabled).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 10 {
			if err := rec.SetDetailCaptureEnabled(ctx, i%2 == 0); err != nil {
				recordError(fmt.Errorf("concurrent SetDetailCaptureEnabled: %w", err))
				return
			}
		}
		if err := rec.SetDetailCaptureEnabled(ctx, true); err != nil {
			recordError(fmt.Errorf("final SetDetailCaptureEnabled(true): %w", err))
		}
	}()

	wg.Wait()

	if errCount.Load() > 0 {
		t.Fatalf("concurrent test encountered %d errors; first: %v", errCount.Load(), firstErr)
	}

	// Every recorded call must reconstruct byte-for-byte with zero secret leakage.
	for callID, wantBody := range recorded {
		got, err := rec.ReconstructWireCall(ctx, callID)
		if err != nil {
			t.Fatalf("ReconstructWireCall(%s): %v", callID, err)
		}
		if !bytes.Equal(got.Body, wantBody) {
			t.Fatalf("ReconstructWireCall(%s) body mismatch", callID)
		}
		if got.Headers.Get("X-Api-Key") != telemetry.RedactedValue {
			t.Fatalf("ReconstructWireCall(%s) X-Api-Key not redacted: %q", callID, got.Headers.Get("X-Api-Key"))
		}
	}
}
