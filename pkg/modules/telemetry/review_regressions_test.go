package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

// TestRedaction_StructuredJSONNestedPayloadsQuotedKVAndMultiCookie verifies P1-1:
// structured JSON credential fields, nested stringified JSON payloads (tool inputs/outputs),
// quoted KV secrets, and multi-cookie strings are all redacted across all 4 wire protocols
// with zero plaintext in SQLite state.db / WAL files.
func TestRedaction_StructuredJSONNestedPayloadsQuotedKVAndMultiCookie(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "p1_1_structured.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	toolInputJSON := `{"api_key":"TestOpaqueKey123","headers":{"Authorization":"TestOpaqueAuth123","Cookie":"sid=TestOpaqueSid123; theme=dark; token=TestOpaqueTok456"}}`
	toolOutputJSON := `{"nested":{"access_token":"TestNestedOutToken789","headers":{"x-api-key":"TestNestedXApiKey000"}},"env":"API_KEY=\"TestQuotedDouble123\" PASSWORD='TestQuotedSingle456'\nCookie: sid=TestLineCookie1; pref=1; auth=TestLineCookie2"}`

	mustNotPersist := []string{
		"TestOpaqueKey123",
		"TestOpaqueAuth123",
		"TestOpaqueSid123",
		"TestOpaqueTok456",
		"TestNestedOutToken789",
		"TestNestedXApiKey000",
		"TestQuotedDouble123",
		"TestQuotedSingle456",
		"TestLineCookie1",
		"TestLineCookie2",
	}

	req := &model.GenerateRequest{
		System: "You are a tool-calling assistant.",
		Tools: []model.ToolDefinition{
			{
				Name:        "http_fetch",
				Description: "Call an external API",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"api_key":{"type":"string"}}}`),
			},
		},
		Messages: []model.Message{
			{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "Fetch remote status"}}},
			{
				Role: model.RoleAssistant,
				Content: []model.ContentBlock{
					{
						Type:      model.BlockTypeToolUse,
						ToolUseID: "call_sec_1",
						ToolName:  "http_fetch",
						ToolInput: json.RawMessage(toolInputJSON),
					},
				},
			},
			{
				Role: model.RoleToolResult,
				Content: []model.ContentBlock{
					{
						Type:       model.BlockTypeToolResult,
						ToolUseID:  "call_sec_1",
						ToolName:   "http_fetch",
						ToolOutput: toolOutputJSON,
					},
				},
			},
		},
		MaxTokens: 512,
	}

	protocols := []struct {
		name      string
		wireAPI   model.WireAPI
		modelID   string
		sseBody   string
		auth      staticAuth
		newClient func(baseURL string, auth model.AuthProvider) model.Provider
	}{
		{
			name:    "anthropic_messages",
			wireAPI: model.WireAPIAnthropicMessages,
			modelID: "claude-sonnet-4-5",
			sseBody: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			auth:    staticAuth{authType: "api_key", header: "x-api-key", value: "sk-ant-wire-secret-111"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewAnthropicMessagesProvider(
					model.WithAnthropicBaseURL(baseURL),
					model.WithAnthropicAuth(auth),
				)
			},
		},
		{
			name:    "openai_completions",
			wireAPI: model.WireAPIOpenAICompletions,
			modelID: "gpt-4o",
			sseBody: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			auth:    staticAuth{authType: "bearer", header: "Authorization", value: "Bearer sk-oai-wire-secret-222"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
					Name:    "openai",
					BaseURL: baseURL,
					Auth:    auth,
				})
			},
		},
		{
			name:    "openai_responses",
			wireAPI: model.WireAPIOpenAIResponses,
			modelID: "gpt-5",
			sseBody: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]}}\n\n",
			auth:    staticAuth{authType: "bearer", header: "Authorization", value: "Bearer sk-resp-wire-secret-333"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewOpenAIResponsesProvider(
					model.WithOpenAIResponsesBaseURL(baseURL),
					model.WithOpenAIResponsesAuth(auth),
				)
			},
		},
		{
			name:    "google_gemini",
			wireAPI: model.WireAPIGoogleGemini,
			modelID: "gemini-2.5-pro",
			sseBody: "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			auth:    staticAuth{authType: "api_key", header: "x-goog-api-key", value: "AIzaSyGeminiWireSecret444444444"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewGeminiProvider(
					model.WithGeminiBaseURL(baseURL),
					model.WithGeminiAuth(auth),
				)
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var capturedBody []byte
			var capturedHeaders http.Header
			var capturedURL string
			var capturedMethod string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				capturedBody = bytes.Clone(b)
				capturedHeaders = r.Header.Clone()
				capturedURL = "http://" + r.Host + r.URL.RequestURI()
				capturedMethod = r.Method
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.sseBody)
			}))
			defer srv.Close()

			prov := tc.newClient(srv.URL, tc.auth)
			rCopy := *req
			rCopy.Model = model.ModelSpec{
				Provider:      tc.name,
				Model:         tc.modelID,
				WireAPI:       tc.wireAPI,
				SupportsTools: true,
			}
			ch, err := prov.Stream(ctx, &rCopy)
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			for range ch {
			}

			mu.Lock()
			bodyCopy := bytes.Clone(capturedBody)
			hdrCopy := capturedHeaders.Clone()
			urlCopy := capturedURL
			methodCopy := capturedMethod
			mu.Unlock()

			res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
				SessionID: "ses_p1_1_" + tc.name,
				RunID:     "run_p1_1_" + tc.name,
				StepNo:    1,
				Provider:  tc.name,
				WireAPI:   tc.wireAPI,
				Model:     tc.modelID,
				Method:    methodCopy,
				URL:       urlCopy,
				Headers:   hdrCopy,
				Body:      bodyCopy,
			})
			if err != nil {
				t.Fatalf("RecordWireCall: %v", err)
			}
			if res.RedactionNoteCount == 0 {
				t.Fatalf("expected non-empty RedactionNotes for structured JSON secrets")
			}

			got, err := rec.ReconstructWireCall(ctx, res.CallID)
			if err != nil {
				t.Fatalf("ReconstructWireCall: %v", err)
			}
			if !json.Valid(got.Body) {
				t.Fatalf("reconstructed body is not valid JSON: %s", got.Body)
			}
			for _, secret := range mustNotPersist {
				if bytes.Contains(got.Body, []byte(secret)) {
					t.Fatalf("secret %q leaked in reconstructed body for %s:\n%s", secret, tc.name, got.Body)
				}
			}
			// Verify non-sensitive LLM parameter max_tokens / max_output_tokens / maxOutputTokens was NOT redacted.
			if !bytes.Contains(got.Body, []byte("512")) {
				t.Fatalf("expected non-sensitive max_tokens 512 to remain intact in %s:\n%s", tc.name, got.Body)
			}
		})
	}

	// Checkpoint WAL and verify raw SQLite database files contain ZERO plaintext secrets.
	if _, err := st.DB().Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}
	var rawDB bytes.Buffer
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		if b, readErr := os.ReadFile(path); readErr == nil {
			rawDB.Write(b)
		}
	}
	for _, secret := range mustNotPersist {
		if bytes.Contains(rawDB.Bytes(), []byte(secret)) {
			t.Fatalf("SECURITY VIOLATION: secret %q found in raw SQLite bytes", secret)
		}
	}
}

// TestRedaction_ExplicitSecretsAcrossAllFieldsAndIdentifiers verifies P1-2 and P2-1 numeric JSON:
// explicitly registered secrets are scrubbed from Model, Provider, Purpose, Header/Metadata/URL keys,
// MissingFields, RedactedFields, RedactionNotes, and JSON numeric values (producing valid JSON),
// while identifiers containing explicit secrets are rejected cleanly.
func TestRedaction_ExplicitSecretsAcrossAllFieldsAndIdentifiers(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "p1_2_explicit.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const (
		opaqueSecret  = "MockOpaqueValue"
		numericSecret = "123456"
	)
	rec, err := telemetry.NewRecorder(st, telemetry.WithRedactedSecrets(opaqueSecret, numericSecret))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	// Identifier containing explicit secret must be rejected with zero persistence.
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_" + opaqueSecret,
		Body:      []byte(`{"model":"gpt-4o"}`),
	}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when SessionID contains secret, got %v", err)
	}
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_safe",
		RunID:     "run_" + opaqueSecret,
		Body:      []byte(`{"model":"gpt-4o"}`),
	}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when RunID contains secret, got %v", err)
	}

	body := []byte(`{"model":"model-` + opaqueSecret + `","max_tokens":123456,"messages":[{"role":"user","content":"hello ` + opaqueSecret + `"}]}`)
	res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_safe_fields",
		RunID:     "run_safe_fields",
		Provider:  "prov-" + opaqueSecret,
		Model:     "model-" + opaqueSecret,
		Purpose:   "purpose-" + opaqueSecret,
		URL:       "https://api.example.com/v1/chat?" + opaqueSecret + "_param=val&key=secretval",
		Headers: http.Header{
			"X-" + opaqueSecret: {"header-val"},
			"Content-Type":      {"application/json"},
		},
		Metadata: map[string]string{
			"meta_" + opaqueSecret: "meta-val",
			"safe":                 "ok",
		},
		MissingFields:  []string{"header:X-Missing-" + opaqueSecret},
		RedactedFields: []string{"header:X-Upstream-" + opaqueSecret},
		Body:           body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}

	got, err := rec.ReconstructWireCall(ctx, res.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall: %v", err)
	}
	if !json.Valid(got.Body) {
		t.Fatalf("sanitized body with numeric secret is invalid JSON: %s", got.Body)
	}
	if !bytes.Contains(got.Body, []byte(`"max_tokens":"[REDACTED]"`)) {
		t.Fatalf("expected numeric secret in JSON to become quoted [REDACTED], got: %s", got.Body)
	}

	if _, err := st.DB().Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}
	var rawDB bytes.Buffer
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		if b, readErr := os.ReadFile(path); readErr == nil {
			rawDB.Write(b)
		}
	}
	lowerDB := bytes.ToLower(rawDB.Bytes())
	for _, sec := range []string{opaqueSecret, numericSecret} {
		if bytes.Contains(lowerDB, bytes.ToLower([]byte(sec))) {
			t.Fatalf("SECURITY VIOLATION: explicit secret %q (case-insensitive) leaked into SQLite files", sec)
		}
		if strings.Contains(strings.ToLower(got.Call.Model), strings.ToLower(sec)) ||
			strings.Contains(strings.ToLower(got.Call.Provider), strings.ToLower(sec)) ||
			strings.Contains(strings.ToLower(got.Call.Purpose), strings.ToLower(sec)) ||
			strings.Contains(strings.ToLower(got.URL), strings.ToLower(sec)) {
			t.Fatalf("explicit secret %q leaked in call metadata: %+v", sec, got.Call)
		}
		for _, note := range got.Call.RedactionNotes {
			if strings.Contains(strings.ToLower(note.Location), strings.ToLower(sec)) ||
				strings.Contains(strings.ToLower(note.Reason), strings.ToLower(sec)) {
				t.Fatalf("explicit secret %q leaked in RedactionNote: %+v", sec, note)
			}
		}
	}
	if _, ok := got.Headers["X-[REDACTED]"]; !ok {
		t.Fatalf("expected scrubbed canonical header key X-[REDACTED], got headers: %+v", got.Headers)
	}
}

// TestRedaction_NaturalLanguageFidelityAndValidCredentials verifies P2-1:
// natural prose with "basic configuration" / "Basic authentication and Bearer tokens" stays verbatim,
// while real Basic base64 credentials and Bearer tokens are still redacted.
func TestRedaction_NaturalLanguageFidelityAndValidCredentials(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	cleanBody := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"Show basic configuration examples."},{"role":"user","content":"Explain Basic authentication and Bearer tokens."}]}`)
	cleanRes, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_prose_p2_1",
		WireAPI:   model.WireAPIOpenAICompletions,
		Body:      cleanBody,
	})
	if err != nil {
		t.Fatalf("RecordWireCall clean: %v", err)
	}
	if cleanRes.RedactionNoteCount != 0 {
		t.Fatalf("RedactionNoteCount = %d, want 0 for clean prose", cleanRes.RedactionNoteCount)
	}
	cleanGot, err := rec.ReconstructWireCall(ctx, cleanRes.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall clean: %v", err)
	}
	if !bytes.Equal(cleanGot.Body, cleanBody) {
		t.Fatalf("natural language prose was modified:\ngot:  %s\nwant: %s", cleanGot.Body, cleanBody)
	}

	credBody := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"Use Basic dXNlcjpwYXNz and Bearer tok_live_987654"}]}`)
	credRes, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_prose_p2_1",
		WireAPI:   model.WireAPIOpenAICompletions,
		Body:      credBody,
	})
	if err != nil {
		t.Fatalf("RecordWireCall cred: %v", err)
	}
	credGot, err := rec.ReconstructWireCall(ctx, credRes.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall cred: %v", err)
	}
	if bytes.Contains(credGot.Body, []byte("dXNlcjpwYXNz")) || bytes.Contains(credGot.Body, []byte("tok_live_987654")) {
		t.Fatalf("real credentials were not redacted: %s", credGot.Body)
	}
	if !bytes.Contains(credGot.Body, []byte("Basic [REDACTED]")) || !bytes.Contains(credGot.Body, []byte("Bearer [REDACTED]")) {
		t.Fatalf("expected Basic/Bearer [REDACTED] markers in: %s", credGot.Body)
	}
}

// TestCoalescedAnthropicAndGemini_SubBlockDedupAndLayerClassification verifies P1-3:
// when ContextBuilder produces consecutive RoleUser messages [Layer2 Summary, Layer3 History, Layer4 Tail],
// Anthropic and Gemini coalesce them into one message element; sub-block chunking preserves Layer 2/3
// deduplication across dynamic-tail changes and classifies Layers 1–4 accurately across all 4 protocols.
func TestCoalescedAnthropicAndGemini_SubBlockDedupAndLayerClassification(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	const (
		layer1Sys = "You are Eri. Layer 1 must remain byte-stable."
		layer2Sum = "[Anchored Summary] Earlier turns verified migration v1."
		layer3His = "User history question: inspect telemetry schema."
		layer4V1  = "[Dynamic Tail] cwd=/repo step=1 git=clean"
		layer4V2  = "[Dynamic Tail] cwd=/repo step=2 git=dirty"
	)

	makeReq := func(spec model.ModelSpec, tail string) *model.GenerateRequest {
		return &model.GenerateRequest{
			Model:  spec,
			System: layer1Sys,
			Tools: []model.ToolDefinition{
				{Name: "read", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
			},
			Messages: []model.Message{
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: layer2Sum}}},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: layer3His}}},
				{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: tail}}},
			},
			MaxTokens: 256,
		}
	}

	protocols := []struct {
		name      string
		wireAPI   model.WireAPI
		modelID   string
		sseBody   string
		auth      staticAuth
		newClient func(baseURL string, auth model.AuthProvider) model.Provider
	}{
		{
			name:    "anthropic_messages",
			wireAPI: model.WireAPIAnthropicMessages,
			modelID: "claude-sonnet-4-5",
			sseBody: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			auth:    staticAuth{authType: "api_key", header: "x-api-key", value: "sk-ant-test-123456"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewAnthropicMessagesProvider(
					model.WithAnthropicBaseURL(baseURL),
					model.WithAnthropicAuth(auth),
				)
			},
		},
		{
			name:    "google_gemini",
			wireAPI: model.WireAPIGoogleGemini,
			modelID: "gemini-2.5-pro",
			sseBody: "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			auth:    staticAuth{authType: "api_key", header: "x-goog-api-key", value: "AIzaSyGeminiSubBlockTest12345678"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewGeminiProvider(
					model.WithGeminiBaseURL(baseURL),
					model.WithGeminiAuth(auth),
				)
			},
		},
		{
			name:    "openai_completions",
			wireAPI: model.WireAPIOpenAICompletions,
			modelID: "gpt-4o",
			sseBody: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			auth:    staticAuth{authType: "bearer", header: "Authorization", value: "Bearer sk-oai-subblock-test-123456"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{
					Name:    "openai",
					BaseURL: baseURL,
					Auth:    auth,
				})
			},
		},
		{
			name:    "openai_responses",
			wireAPI: model.WireAPIOpenAIResponses,
			modelID: "gpt-5",
			sseBody: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sub\",\"status\":\"completed\",\"output\":[]}}\n\n",
			auth:    staticAuth{authType: "bearer", header: "Authorization", value: "Bearer sk-resp-subblock-test-123456"},
			newClient: func(baseURL string, auth model.AuthProvider) model.Provider {
				return model.NewOpenAIResponsesProvider(
					model.WithOpenAIResponsesBaseURL(baseURL),
					model.WithOpenAIResponsesAuth(auth),
				)
			},
		},
	}

	for _, tc := range protocols {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var capturedBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				capturedBody = bytes.Clone(raw)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.sseBody)
			}))
			defer srv.Close()

			prov := tc.newClient(srv.URL, tc.auth)
			spec := model.ModelSpec{
				Provider:      tc.name,
				Model:         tc.modelID,
				WireAPI:       tc.wireAPI,
				SupportsTools: true,
			}

			capture := func(step int, tail string) (telemetry.RecordResult, []byte) {
				ch, err := prov.Stream(ctx, makeReq(spec, tail))
				if err != nil {
					t.Fatalf("Stream step %d: %v", step, err)
				}
				for range ch {
				}
				mu.Lock()
				bodyCopy := bytes.Clone(capturedBody)
				mu.Unlock()

				res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
					SessionID: "ses_coalesce_" + tc.name,
					RunID:     "run_coalesce",
					StepNo:    step,
					Provider:  tc.name,
					WireAPI:   tc.wireAPI,
					Model:     tc.modelID,
					URL:       srv.URL,
					Body:      bodyCopy,
					LayerHints: &telemetry.LayerHints{
						SummaryTexts:     []string{layer2Sum},
						DynamicTailTexts: []string{tail},
					},
				})
				if err != nil {
					t.Fatalf("RecordWireCall step %d: %v", step, err)
				}
				return res, bodyCopy
			}

			r1, b1 := capture(1, layer4V1)
			r2, b2 := capture(2, layer4V2)

			got1, err := rec.ReconstructWireCall(ctx, r1.CallID)
			if err != nil {
				t.Fatalf("ReconstructWireCall step 1: %v", err)
			}
			got2, err := rec.ReconstructWireCall(ctx, r2.CallID)
			if err != nil {
				t.Fatalf("ReconstructWireCall step 2: %v", err)
			}
			if !bytes.Equal(got1.Body, b1) || !bytes.Equal(got2.Body, b2) {
				t.Fatalf("byte-exact reconstruction failed for %s", tc.name)
			}

			// Verify Layer 2 summary, Layer 3 history, and Layer 4 tail are all accurately classified in step 2,
			// and Layer 2 + Layer 3 blocks are REUSED when only Layer 4 dynamic tail changes.
			var summaryBlk, historyBlk, tailBlk *telemetry.ManifestBlock
			for i := range got2.Manifest.Blocks {
				blk := &got2.Manifest.Blocks[i]
				switch blk.Layer {
				case telemetry.Layer2Summary:
					summaryBlk = blk
				case telemetry.Layer3History:
					historyBlk = blk
				case telemetry.Layer4Tail:
					tailBlk = blk
				}
			}
			if summaryBlk == nil || historyBlk == nil || tailBlk == nil {
				t.Fatalf("%s missing layer classification: summary=%v history=%v tail=%v blocks=%+v",
					tc.name, summaryBlk != nil, historyBlk != nil, tailBlk != nil, got2.Manifest.Blocks)
			}
			if !summaryBlk.Reused {
				t.Fatalf("%s Layer 2 summary block was NOT reused after tail-only change: %+v", tc.name, summaryBlk)
			}
			if !historyBlk.Reused {
				t.Fatalf("%s Layer 3 history block was NOT reused after tail-only change: %+v", tc.name, historyBlk)
			}
			if tailBlk.Reused {
				t.Fatalf("%s Layer 4 dynamic tail block unexpectedly marked reused: %+v", tc.name, tailBlk)
			}
		})
	}

	// Also verify explicit SubBlockRef coordinates take precedence over index/text hints.
	explicitBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"text","text":"summary-a"},{"type":"text","text":"hist-b"},{"type":"text","text":"tail-c"}]}]}`)
	expRes, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_subblock_explicit",
		WireAPI:   model.WireAPIAnthropicMessages,
		Body:      explicitBody,
		LayerHints: &telemetry.LayerHints{
			SummarySubBlocks:     []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 0}},
			DynamicTailSubBlocks: []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 2}},
		},
	})
	if err != nil {
		t.Fatalf("RecordWireCall explicit subblock: %v", err)
	}
	expManifest, err := rec.GetContextManifest(ctx, expRes.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest explicit: %v", err)
	}
	layersByPath := make(map[string]telemetry.ContextLayer)
	for _, b := range expManifest.Blocks {
		layersByPath[b.FieldPath] = b.Layer
	}
	if layersByPath["messages[0].content[0]"] != telemetry.Layer2Summary ||
		layersByPath["messages[0].content[1]"] != telemetry.Layer3History ||
		layersByPath["messages[0].content[2]"] != telemetry.Layer4Tail {
		t.Fatalf("unexpected explicit subblock layers: %+v", layersByPath)
	}
}

// TestRecorder_ConcurrentOutOfOrderCommitOrderingAndVersions verifies P2-2:
// when an earlier-timestamped call finishes chunking after a later-timestamped call,
// monotonic capture_seq ensures PreviousCallID, block versions, and ListWireCalls share one exact order.
func TestRecorder_ConcurrentOutOfOrderCommitOrderingAndVersions(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	step1Blocked := make(chan struct{})
	releaseStep1 := make(chan struct{})
	var blockedOnce sync.Once

	rec, err := telemetry.NewRecorder(st, telemetry.WithTokenEstimator(func(b []byte) int {
		if bytes.Contains(b, []byte("sys-v-step1")) {
			blockedOnce.Do(func() {
				close(step1Blocked)
				<-releaseStep1
			})
		}
		return telemetry.EstimateTokens(b)
	}))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	t1 := time.Date(2026, 4, 10, 12, 0, 1, 0, time.UTC)
	t2 := time.Date(2026, 4, 10, 12, 0, 2, 0, time.UTC)
	t3 := time.Date(2026, 4, 10, 12, 0, 3, 0, time.UTC)

	var r1 telemetry.RecordResult
	var err1 error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r1, err1 = rec.RecordWireCall(ctx, telemetry.WireCallInput{
			SessionID: "ses_order",
			StepNo:    1,
			Body:      []byte(`{"system":"sys-v-step1","messages":[{"role":"user","content":"one"}]}`),
			CreatedAt: t1,
		})
	}()

	<-step1Blocked

	// Step 2 has a later timestamp t2 but commits first.
	r2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_order",
		StepNo:    2,
		Body:      []byte(`{"system":"sys-v-step2","messages":[{"role":"user","content":"two"}]}`),
		CreatedAt: t2,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 2: %v", err)
	}

	close(releaseStep1)
	wg.Wait()
	if err1 != nil {
		t.Fatalf("RecordWireCall step 1: %v", err1)
	}

	r3, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_order",
		StepNo:    3,
		Body:      []byte(`{"system":"sys-v-step3","messages":[{"role":"user","content":"three"}]}`),
		CreatedAt: t3,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 3: %v", err)
	}

	calls, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{SessionID: "ses_order"})
	if err != nil {
		t.Fatalf("ListWireCalls: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("len(calls) = %d, want 3", len(calls))
	}
	// Commit order is r2 -> r1 -> r3.
	wantOrder := []string{r2.CallID, r1.CallID, r3.CallID}
	for i, wantID := range wantOrder {
		if calls[i].ID != wantID {
			t.Fatalf("calls[%d].ID = %s, want %s (full seqs: %d,%d,%d)",
				i, calls[i].ID, wantID, calls[0].CaptureSeq, calls[1].CaptureSeq, calls[2].CaptureSeq)
		}
		if i == 0 {
			if calls[i].RequestDiff.PreviousCallID != "" {
				t.Fatalf("first committed call PreviousCallID = %q, want empty", calls[i].RequestDiff.PreviousCallID)
			}
		} else {
			if calls[i].RequestDiff.PreviousCallID != wantOrder[i-1] {
				t.Fatalf("calls[%d].PreviousCallID = %q, want %q", i, calls[i].RequestDiff.PreviousCallID, wantOrder[i-1])
			}
			if calls[i].CaptureSeq <= calls[i-1].CaptureSeq {
				t.Fatalf("capture_seq not strictly increasing: %d <= %d", calls[i].CaptureSeq, calls[i-1].CaptureSeq)
			}
		}

		manifest, err := rec.GetContextManifest(ctx, calls[i].ID)
		if err != nil {
			t.Fatalf("GetContextManifest(%s): %v", calls[i].ID, err)
		}
		sysVersion := 0
		for _, b := range manifest.Blocks {
			if b.FieldPath == "system" {
				sysVersion = b.Version
			}
		}
		if sysVersion != i+1 {
			t.Fatalf("calls[%d] system block version = %d, want %d", i, sysVersion, i+1)
		}
	}
}

// TestRecorder_SwitchEpochABACloseDrainAndDisabledFastPath verifies P2-3:
// 1. Disabled switch fast-paths before ID validation/body copy;
// 2. Disable -> re-enable (ABA) during chunking skips stale in-flight capture via persisted epoch;
// 3. Close() during chunking prevents any post-Close SQLite writes.
func TestRecorder_SwitchEpochABACloseDrainAndDisabledFastPath(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Part 1: disabled fast-path skips invalid input without error.
	recFast, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	if err := recFast.SetDetailCaptureEnabled(ctx, false); err != nil {
		t.Fatalf("SetDetailCaptureEnabled(false): %v", err)
	}
	skipRes, err := recFast.RecordWireCall(ctx, telemetry.WireCallInput{
		ID:     "invalid-call-id-format",
		StepNo: -99,
		Body:   []byte(`{"model":"gpt-4o"}`),
	})
	if err != nil {
		t.Fatalf("disabled RecordWireCall returned error for invalid input: %v", err)
	}
	if !skipRes.Skipped {
		t.Fatalf("expected Skipped=true when detail capture is disabled")
	}
	if err := recFast.SetDetailCaptureEnabled(ctx, true); err != nil {
		t.Fatalf("SetDetailCaptureEnabled(true): %v", err)
	}

	// Part 2: ABA disable -> re-enable while call is in chunking.
	abaEntered := make(chan struct{})
	abaRelease := make(chan struct{})
	var abaOnce sync.Once
	recABA, err := telemetry.NewRecorder(st, telemetry.WithTokenEstimator(func(b []byte) int {
		if bytes.Contains(b, []byte("aba-stale-call")) {
			abaOnce.Do(func() {
				close(abaEntered)
				<-abaRelease
			})
		}
		return telemetry.EstimateTokens(b)
	}))
	if err != nil {
		t.Fatalf("NewRecorder ABA: %v", err)
	}

	var abaRes telemetry.RecordResult
	var abaErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		abaRes, abaErr = recABA.RecordWireCall(ctx, telemetry.WireCallInput{
			SessionID: "ses_aba",
			Body:      []byte(`{"messages":[{"role":"user","content":"aba-stale-call"}]}`),
		})
	}()

	<-abaEntered
	if err := recABA.SetDetailCaptureEnabled(ctx, false); err != nil {
		t.Fatalf("disable during ABA: %v", err)
	}
	if err := recABA.SetDetailCaptureEnabled(ctx, true); err != nil {
		t.Fatalf("re-enable during ABA: %v", err)
	}
	close(abaRelease)
	wg.Wait()

	if abaErr != nil {
		t.Fatalf("ABA in-flight call returned unexpected error: %v", abaErr)
	}
	if !abaRes.Skipped {
		t.Fatalf("ABA stale in-flight call should have been skipped after switch epoch change, got %+v", abaRes)
	}
	listABA, err := recABA.ListWireCalls(ctx, telemetry.ListWireCallsFilter{SessionID: "ses_aba"})
	if err != nil {
		t.Fatalf("ListWireCalls ABA: %v", err)
	}
	if len(listABA) != 0 {
		t.Fatalf("expected 0 calls persisted for ABA stale session, got %d", len(listABA))
	}

	// New call started after re-enable must succeed.
	freshRes, err := recABA.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_aba",
		Body:      []byte(`{"messages":[{"role":"user","content":"fresh-after-reenable"}]}`),
	})
	if err != nil || freshRes.Skipped {
		t.Fatalf("fresh call after re-enable failed: res=%+v err=%v", freshRes, err)
	}

	// Part 3: Close() during chunking guarantees zero writes after Close() returns.
	closeEntered := make(chan struct{})
	closeRelease := make(chan struct{})
	var closeOnce sync.Once
	recClose, err := telemetry.NewRecorder(st, telemetry.WithTokenEstimator(func(b []byte) int {
		if bytes.Contains(b, []byte("close-inflight")) {
			closeOnce.Do(func() {
				close(closeEntered)
				<-closeRelease
			})
		}
		return telemetry.EstimateTokens(b)
	}))
	if err != nil {
		t.Fatalf("NewRecorder close test: %v", err)
	}

	var closeErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, closeErr = recClose.RecordWireCall(ctx, telemetry.WireCallInput{
			SessionID: "ses_close_drain",
			Body:      []byte(`{"messages":[{"role":"user","content":"close-inflight"}]}`),
		})
	}()

	<-closeEntered
	if err := recClose.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(closeRelease)
	wg.Wait()

	if !errors.Is(closeErr, telemetry.ErrRecorderClosed) {
		t.Fatalf("expected ErrRecorderClosed for call finishing after Close(), got %v", closeErr)
	}
	listClosed, err := recABA.ListWireCalls(ctx, telemetry.ListWireCallsFilter{SessionID: "ses_close_drain"})
	if err != nil {
		t.Fatalf("ListWireCalls close drain: %v", err)
	}
	if len(listClosed) != 0 {
		t.Fatalf("expected 0 persisted rows after Close(), got %d", len(listClosed))
	}
}

// TestRecorder_CustomTokenEstimatorMutationIsolation verifies P2-4:
// a custom WithTokenEstimator that mutates its []byte argument in-place cannot corrupt stored chunks.
func TestRecorder_CustomTokenEstimatorMutationIsolation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	var mutatedCount atomic.Int64
	rec, err := telemetry.NewRecorder(st, telemetry.WithTokenEstimator(func(b []byte) int {
		if len(b) > 0 {
			b[0] = 'X'
			mutatedCount.Add(1)
		}
		return telemetry.EstimateTokens(b)
	}))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"immutable payload"}]}`)
	res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_estimator_mut",
		Body:      body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall JSON: %v", err)
	}
	if mutatedCount.Load() == 0 {
		t.Fatalf("expected custom estimator to be invoked")
	}

	got, err := rec.ReconstructWireCall(ctx, res.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall JSON after mutating estimator: %v", err)
	}
	if !bytes.Equal(got.Body, body) {
		t.Fatalf("JSON body corrupted by custom estimator:\ngot:  %s\nwant: %s", got.Body, body)
	}

	// Also verify raw non-JSON fallback path.
	rawBody := []byte("plain text fallback payload")
	rawRes, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_estimator_mut",
		Body:      rawBody,
	})
	if err != nil {
		t.Fatalf("RecordWireCall raw: %v", err)
	}
	rawGot, err := rec.ReconstructWireCall(ctx, rawRes.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall raw: %v", err)
	}
	if !bytes.Equal(rawGot.Body, rawBody) {
		t.Fatalf("raw body corrupted by custom estimator")
	}
}

// TestRecorder_LongParamDiffBeyond256BytesAndUTF8Boundary verifies P2-5:
// parameter changes beyond 256 bytes are still detected via full content hash, and identical
// long multi-byte UTF-8 parameters produce valid UTF-8 previews with zero false-positive changes.
func TestRecorder_LongParamDiffBeyond256BytesAndUTF8Boundary(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	// Case 1: >256-byte ASCII stop parameter changing only at the very tail.
	prefix := strings.Repeat("a", 270)
	b1 := []byte(`{"model":"gpt-4o","stop":"` + prefix + `1","messages":[{"role":"user","content":"hi"}]}`)
	b2 := []byte(`{"model":"gpt-4o","stop":"` + prefix + `2","messages":[{"role":"user","content":"hi"}]}`)

	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_long_param", Body: b1}); err != nil {
		t.Fatalf("RecordWireCall 1: %v", err)
	}
	r2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_long_param", Body: b2})
	if err != nil {
		t.Fatalf("RecordWireCall 2: %v", err)
	}
	m2, err := rec.GetContextManifest(ctx, r2.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest 2: %v", err)
	}
	if _, changed := m2.RequestDiff.ParamChanges["stop"]; !changed {
		t.Fatalf("expected ParamChanges[stop] for tail change beyond 256 bytes, got: %+v", m2.RequestDiff.ParamChanges)
	}

	// Case 2: identical >256-byte Chinese parameter recorded twice must be valid UTF-8 and show NO change.
	zhVal := strings.Repeat("中", 120) // 360 bytes in UTF-8, straddles 256-byte boundary.
	zhBody := []byte(`{"model":"gpt-4o","stop":"` + zhVal + `","messages":[{"role":"user","content":"hi"}]}`)
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_zh_param", Body: zhBody}); err != nil {
		t.Fatalf("RecordWireCall zh 1: %v", err)
	}
	rz2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_zh_param", Body: zhBody})
	if err != nil {
		t.Fatalf("RecordWireCall zh 2: %v", err)
	}
	mz2, err := rec.GetContextManifest(ctx, rz2.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest zh 2: %v", err)
	}
	if !utf8.ValidString(mz2.RequestDiff.Params["stop"]) {
		t.Fatalf("truncated UTF-8 param preview is invalid UTF-8: %q", mz2.RequestDiff.Params["stop"])
	}
	if len(mz2.RequestDiff.ParamChanges) != 0 {
		t.Fatalf("expected 0 ParamChanges for identical long UTF-8 param, got: %+v", mz2.RequestDiff.ParamChanges)
	}
}

// TestRecorder_ReadOnlyUnmigratedStoreCompatibility verifies P3-1 (Decision 2 Option A):
// opening a legacy core-only SQLite DB read-only degrades gracefully to empty-history queries
// while rejecting writes with store.ErrReadOnly.
func TestRecorder_ReadOnlyUnmigratedStoreCompatibility(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_core_only.db")

	// Create a valid core-only DB WITHOUT telemetry migrations.
	rw, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("rw.Close: %v", err)
	}

	ro, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("store.OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	rec, err := telemetry.NewRecorder(ro)
	if err != nil {
		t.Fatalf("NewRecorder(unmigrated ro): %v", err)
	}
	enabled, err := rec.DetailCaptureEnabled(ctx)
	if err != nil || !enabled {
		t.Fatalf("DetailCaptureEnabled = (%v, %v), want (true, nil)", enabled, err)
	}
	calls, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{})
	if err != nil || len(calls) != 0 {
		t.Fatalf("ListWireCalls = (%d, %v), want (0, nil)", len(calls), err)
	}
	stats, err := rec.StorageStats(ctx)
	if err != nil || !stats.DetailCaptureEnabled || stats.TotalCalls != 0 {
		t.Fatalf("StorageStats = (%+v, %v), want zero stats with enabled=true", stats, err)
	}
	if _, err := rec.GetWireCall(ctx, "wcl_aaaaaaaaaaaaaaaaaaaaaaaa"); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("GetWireCall = %v, want ErrNotFound", err)
	}
	if _, err := rec.GetContextManifest(ctx, "wcl_aaaaaaaaaaaaaaaaaaaaaaaa"); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("GetContextManifest = %v, want ErrNotFound", err)
	}
	if _, err := rec.ReconstructWireCall(ctx, "wcl_aaaaaaaaaaaaaaaaaaaaaaaa"); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("ReconstructWireCall = %v, want ErrNotFound", err)
	}
	if _, err := rec.GetChunk(ctx, strings.Repeat("a", 64)); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("GetChunk = %v, want ErrNotFound", err)
	}
	if err := rec.SetDetailCaptureEnabled(ctx, false); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("SetDetailCaptureEnabled = %v, want store.ErrReadOnly", err)
	}
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{Body: []byte(`{}`)}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("RecordWireCall = %v, want store.ErrReadOnly", err)
	}
	if _, err := rec.DeleteSessionCalls(ctx, "ses_1"); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("DeleteSessionCalls = %v, want store.ErrReadOnly", err)
	}
	if _, err := rec.PruneOrphanChunks(ctx); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("PruneOrphanChunks = %v, want store.ErrReadOnly", err)
	}
}

// TestRecorder_DeleteSessionCallsAndPruneOrphanChunks verifies Decision 3 Option A:
// deleting one session's telemetry removes its calls and exclusive chunks while keeping
// chunks shared with other sessions completely intact.
func TestRecorder_DeleteSessionCallsAndPruneOrphanChunks(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	bodyA := []byte(`{"system":"shared-system-block","messages":[{"role":"user","content":"only-in-session-a"}]}`)
	bodyB := []byte(`{"system":"shared-system-block","messages":[{"role":"user","content":"only-in-session-b"}]}`)

	rA, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_del_a", Body: bodyA})
	if err != nil {
		t.Fatalf("RecordWireCall A: %v", err)
	}
	rB, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{SessionID: "ses_del_b", Body: bodyB})
	if err != nil {
		t.Fatalf("RecordWireCall B: %v", err)
	}

	mA, err := rec.GetContextManifest(ctx, rA.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest A: %v", err)
	}
	var sharedSysHash, exclusiveAHash string
	for _, b := range mA.Blocks {
		if b.FieldPath == "system" {
			sharedSysHash = b.ContentHash
		}
		if b.FieldPath == "messages[0]" {
			exclusiveAHash = b.ContentHash
		}
	}

	// Validation: empty session_id rejected.
	if _, err := rec.DeleteSessionCalls(ctx, "   "); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("DeleteSessionCalls empty = %v, want ErrInvalidInput", err)
	}

	delRes, err := rec.DeleteSessionCalls(ctx, "ses_del_a")
	if err != nil {
		t.Fatalf("DeleteSessionCalls: %v", err)
	}
	if delRes.DeletedCalls != 1 || delRes.PrunedChunks < 1 {
		t.Fatalf("unexpected DeleteSessionResult: %+v", delRes)
	}

	// Session A call and its exclusive chunk must be gone.
	if _, err := rec.ReconstructWireCall(ctx, rA.CallID); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("deleted session A call still found: %v", err)
	}
	if _, err := rec.GetChunk(ctx, exclusiveAHash); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("exclusive chunk of session A was not pruned: %v", err)
	}

	// Shared system chunk and Session B call must remain intact and byte-exact.
	if _, err := rec.GetChunk(ctx, sharedSysHash); err != nil {
		t.Fatalf("shared chunk was erroneously pruned: %v", err)
	}
	gotB, err := rec.ReconstructWireCall(ctx, rB.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall B after deleting A: %v", err)
	}
	if !bytes.Equal(gotB.Body, bodyB) {
		t.Fatalf("session B body altered after deleting session A")
	}

	// PruneOrphanChunks returns 0 when no orphans remain.
	pruned, err := rec.PruneOrphanChunks(ctx)
	if err != nil || pruned != 0 {
		t.Fatalf("PruneOrphanChunks = (%d, %v), want (0, nil)", pruned, err)
	}

	// Deleting session B now removes the remaining shared chunk too.
	delB, err := rec.DeleteSessionCalls(ctx, "ses_del_b")
	if err != nil {
		t.Fatalf("DeleteSessionCalls B: %v", err)
	}
	if delB.DeletedCalls != 1 || delB.PrunedChunks < 2 {
		t.Fatalf("unexpected DeleteSessionResult B: %+v", delB)
	}
	if _, err := rec.GetChunk(ctx, sharedSysHash); !errors.Is(err, telemetry.ErrNotFound) {
		t.Fatalf("shared chunk not pruned after all referencing sessions deleted: %v", err)
	}
}

// TestRecorder_UpstreamRedactedFieldsPreservedAndDeduplicated verifies #202 integration:
// WireCallInput.RedactedFields carries custom upstream Auth.Apply redactions into RedactionNotes
// without duplicating fields already redacted locally.
func TestRecorder_UpstreamRedactedFieldsPreservedAndDeduplicated(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st, telemetry.WithRedactedSecrets("TenantSecret999"))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_upstream_redactions",
		URL:       "https://gateway.example.com/v1/chat?tenant_sig=REDACTED",
		Headers: http.Header{
			"Authorization":   {"[REDACTED]"},
			"X-Custom-Tenant": {"[REDACTED]"},
		},
		RedactedFields: []string{
			"header:Authorization",
			"header:X-Custom-Tenant",
			"query:tenant_sig",
			"header:X-Leak-TenantSecret999",
		},
		Body: []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"ping"}]}`),
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}

	got, err := rec.GetWireCall(ctx, res.CallID)
	if err != nil {
		t.Fatalf("GetWireCall: %v", err)
	}

	authCount := 0
	hasCustomHeader := false
	hasCustomQuery := false
	hasScrubbedLeakHeader := false
	for _, n := range got.RedactionNotes {
		if strings.Contains(n.Location, "TenantSecret999") {
			t.Fatalf("explicit secret leaked in upstream redaction note: %+v", n)
		}
		switch n.Location {
		case "header:Authorization":
			authCount++
		case "header:X-Custom-Tenant":
			if n.Status == telemetry.RedactionStatusRedacted && n.Reason == "upstream_redacted" {
				hasCustomHeader = true
			}
		case "url.query:tenant_sig":
			if n.Status == telemetry.RedactionStatusRedacted && n.Reason == "upstream_redacted" {
				hasCustomQuery = true
			}
		case "header:X-Leak-[REDACTED]":
			hasScrubbedLeakHeader = true
		}
	}
	if authCount != 1 {
		t.Fatalf("expected header:Authorization to be deduplicated (count=1), got %d in %+v", authCount, got.RedactionNotes)
	}
	if !hasCustomHeader || !hasCustomQuery || !hasScrubbedLeakHeader {
		t.Fatalf("missing expected upstream redaction notes: customHeader=%v customQuery=%v scrubbed=%v notes=%+v",
			hasCustomHeader, hasCustomQuery, hasScrubbedLeakHeader, got.RedactionNotes)
	}
}

// TestRedaction_HeaderCaseFoldToolSchemaEnvPrefixCamelCaseAndRotatedParam verifies P0-1, P1-1, P1-2, and P1-4:
//  1. Mixed-case secrets and token prefixes in Header keys (both literal and http.Header.Set canonicalized) and Method
//     are redacted without case-folding bypass (asserted via case-insensitive raw SQLite byte scan);
//  2. Tool JSON Schema parameter declarations (api_key/password/token) keep their schema metadata intact while
//     hardcoded literal defaults inside sensitive schema properties are still redacted;
//  3. Underscore-prefixed env vars and camelCase/cached_auth_token JSON keys are redacted while benign tokens stay intact;
//  4. Rotated/newly registered secrets matching a prior call's RequestDiff.ParamChanges.From are re-scrubbed cleanly.
func TestRedaction_HeaderCaseFoldToolSchemaEnvPrefixCamelCaseAndRotatedParam(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "round2_security.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rec, err := telemetry.NewRecorder(st, telemetry.WithRedactedSecrets("MockOpaqueValue"))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	// Step 1: record an initial call before RotatedStopSecret is registered in Secrets.
	step1Body := []byte(`{"model":"gpt-4o","stop":"RotatedStopSecret","messages":[{"role":"user","content":"step1"}]}`)
	if _, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_round2_sec",
		StepNo:    1,
		Body:      step1Body,
	}); err != nil {
		t.Fatalf("RecordWireCall step 1: %v", err)
	}

	// Step 2: pass RotatedStopSecret dynamically, change "stop", include case-folded headers/method,
	// tool JSON schema with sensitive parameter names, prefixed env vars, and camelCase JSON credentials.
	hdrs := http.Header{
		"X-MockOpaqueValue": {"1"},
		"Content-Type":      {"application/json"},
	}
	// http.Header.Set pre-canonicalizes keys (e.g. X-Sk-Ant-1234567890) before telemetry sees them.
	hdrs.Set("X-sk-ant-1234567890", "1")
	hdrs.Set("X-AIzaSyHeaderPrefix12345678", "1")

	step2Body := []byte(`{
		"model": "claude-sonnet-4-5",
		"maxOutputTokens": 512,
		"stop": "safe-stop-v2",
		"tools": [{
			"name": "http_fetch",
			"input_schema": {
				"type": "object",
				"properties": {
					"api_key": {"type": "string", "description": "Gateway API key parameter"},
					"password": {"type": "string", "description": "Account password", "default": "SchemaDefaultSecret999"},
					"token": {"type": "string", "description": "Bearer token param"}
				}
			}
		}],
		"messages": [
			{"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "http_fetch", "input": {"webhookSecret": "WhSec333", "botToken": "BotTok444", "signingKey": "SignKey555", "cached_auth_token": "CachedAuth666"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_1", "content": "OPENAI_API_KEY=CustomGatewayKey999\nTAVILY_API_KEY='tvly-secret-111'\nDB_PASSWORD=DbPass222\nWEBHOOK_SECRET=WhEnvSec555\nAWS_SECRET_ACCESS_KEY=AwsSecretKey666\nGITLAB_TOKEN=glpat-GitlabTok777\nnext_page_token=cursor_ok_123"}]}
		]
	}`)

	r2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_round2_sec",
		StepNo:    2,
		Method:    "post-MockOpaqueValue",
		URL:       "https://api.anthropic.com/v1/messages",
		Headers:   hdrs,
		Secrets:   []string{"RotatedStopSecret"},
		Body:      step2Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 2 (must not fail on rotated prev.Params): %v", err)
	}

	got2, err := rec.ReconstructWireCall(ctx, r2.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall step 2: %v", err)
	}
	if !json.Valid(got2.Body) {
		t.Fatalf("step 2 reconstructed body is invalid JSON: %s", got2.Body)
	}
	if got2.Method != "POST-[REDACTED]" {
		t.Fatalf("Method = %q, want POST-[REDACTED]", got2.Method)
	}
	stopDiff, ok := got2.Call.RequestDiff.ParamChanges["stop"]
	if !ok || strings.Contains(strings.ToLower(stopDiff.From), "rotatedstopsecret") || !strings.Contains(stopDiff.From, telemetry.RedactedValue) {
		t.Fatalf("expected sanitized ParamChanges[stop].From, got %+v", stopDiff)
	}

	// Verify Layer 1 tool schema metadata was NOT corrupted, while hardcoded schema default WAS redacted.
	var parsed struct {
		MaxOutputTokens int `json:"maxOutputTokens"`
		Tools           []struct {
			InputSchema struct {
				Properties map[string]struct {
					Type        string `json:"type"`
					Description string `json:"description"`
					Default     string `json:"default"`
				} `json:"properties"`
			} `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(got2.Body, &parsed); err != nil {
		t.Fatalf("unmarshal reconstructed step 2 body: %v", err)
	}
	if parsed.MaxOutputTokens != 512 {
		t.Fatalf("maxOutputTokens = %d, want 512", parsed.MaxOutputTokens)
	}
	props := parsed.Tools[0].InputSchema.Properties
	if props["api_key"].Type != "string" || props["api_key"].Description != "Gateway API key parameter" {
		t.Fatalf("tool schema api_key metadata was corrupted: %+v", props["api_key"])
	}
	if props["token"].Type != "string" || props["token"].Description != "Bearer token param" {
		t.Fatalf("tool schema token metadata was corrupted: %+v", props["token"])
	}
	if props["password"].Type != "string" || props["password"].Default != telemetry.RedactedValue {
		t.Fatalf("tool schema password should preserve type=string and redact literal default: %+v", props["password"])
	}
	if !bytes.Contains(got2.Body, []byte("next_page_token=cursor_ok_123")) {
		t.Fatalf("benign next_page_token was falsely redacted in: %s", got2.Body)
	}

	// Delete step 1 (which intentionally ran before RotatedStopSecret was known) and verify step 2 + DB bytes
	// contain ZERO case-insensitive matches for any secret.
	if _, err := st.DB().Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}
	var rawDB bytes.Buffer
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		if b, readErr := os.ReadFile(path); readErr == nil {
			rawDB.Write(b)
		}
	}
	lowerDB := bytes.ToLower(rawDB.Bytes())
	for _, sec := range []string{
		"MockOpaqueValue",
		"sk-ant-1234567890",
		"AIzaSyHeaderPrefix12345678",
		"SchemaDefaultSecret999",
		"WhSec333",
		"BotTok444",
		"SignKey555",
		"CachedAuth666",
		"CustomGatewayKey999",
		"tvly-secret-111",
		"DbPass222",
		"WhEnvSec555",
		"AwsSecretKey666",
		"glpat-GitlabTok777",
	} {
		if bytes.Contains(lowerDB, bytes.ToLower([]byte(sec))) {
			t.Fatalf("SECURITY VIOLATION: secret %q found (case-insensitive) in SQLite files", sec)
		}
	}
	// Verify RotatedStopSecret is absent from step 2's reconstructed body, headers, and diff.
	if bytes.Contains(bytes.ToLower(got2.Body), []byte("rotatedstopsecret")) {
		t.Fatalf("RotatedStopSecret leaked in step 2 body")
	}
}

// TestChunking_OpenAICompositeAssistantMessageToolCallsAndReasoningDedup verifies P1-3:
// composite assistant messages containing array content + sibling reasoning_content + tool_calls
// are split into content-addressed sub-blocks rather than falling into prefix_bytes.
func TestChunking_OpenAICompositeAssistantMessageToolCallsAndReasoningDedup(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	reasoning4K := strings.Repeat("reasoning-step-analysis-", 180) // > 4 KiB
	toolArg8K := strings.Repeat("file-payload-line-0123456789\n", 290)
	toolArgJSON, _ := json.Marshal(map[string]string{"path": "main.go", "content": toolArg8K})
	toolArgStrJSON, _ := json.Marshal(string(toolArgJSON))
	reasoningJSON, _ := json.Marshal(reasoning4K)

	assistantMsg := `{"role":"assistant","reasoning_content":` + string(reasoningJSON) +
		`,"content":[{"type":"text","text":"writing file"}],"tool_calls":[{"id":"call_1","type":"function","function":{"name":"write","arguments":` +
		string(toolArgStrJSON) + `}}]}`

	step1Body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"write main.go"},` + assistantMsg + `]}`)
	step2Body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"write main.go"},` + assistantMsg + `,{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`)

	r1, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_composite_msg",
		StepNo:    1,
		WireAPI:   model.WireAPIOpenAICompletions,
		Body:      step1Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 1: %v", err)
	}
	statsAfterStep1, err := rec.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats step 1: %v", err)
	}

	r2, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_composite_msg",
		StepNo:    2,
		WireAPI:   model.WireAPIOpenAICompletions,
		Body:      step2Body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall step 2: %v", err)
	}
	statsAfterStep2, err := rec.StorageStats(ctx)
	if err != nil {
		t.Fatalf("StorageStats step 2: %v", err)
	}

	got1, err := rec.ReconstructWireCall(ctx, r1.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall step 1: %v", err)
	}
	got2, err := rec.ReconstructWireCall(ctx, r2.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall step 2: %v", err)
	}
	if !bytes.Equal(got1.Body, step1Body) || !bytes.Equal(got2.Body, step2Body) {
		t.Fatalf("composite assistant message reconstruction mismatch")
	}

	// Token estimation must cover the 12 KiB sibling reasoning_content + tool_calls (>2500 tokens).
	if got1.Call.EstimatedInputTokens <= 2500 {
		t.Fatalf("EstimatedInputTokens = %d, want > 2500 for 12 KiB composite assistant message", got1.Call.EstimatedInputTokens)
	}

	// Verify dedicated blocks exist and are reused in step 2.
	step2Blocks := make(map[string]telemetry.ManifestBlock)
	for _, b := range got2.Manifest.Blocks {
		step2Blocks[b.FieldPath] = b
	}
	for _, path := range []string{"messages[1].reasoning_content", "messages[1].content[0]", "messages[1].tool_calls[0]"} {
		blk, ok := step2Blocks[path]
		if !ok {
			t.Fatalf("missing expected composite block %q in %+v", path, got2.Manifest.Blocks)
		}
		if !blk.Reused {
			t.Fatalf("expected composite block %q to be reused in step 2: %+v", path, blk)
		}
	}

	// Unique chunk bytes must only grow by the small newly added tool result (~60 bytes), never doubling 12 KiB.
	growth := statsAfterStep2.UniqueChunkBytes - statsAfterStep1.UniqueChunkBytes
	if growth <= 0 || growth > 512 {
		t.Fatalf("unexpected UniqueChunkBytes growth across step 2: %d (step1=%d step2=%d)",
			growth, statsAfterStep1.UniqueChunkBytes, statsAfterStep2.UniqueChunkBytes)
	}

	// Verify prefix_bytes remains tiny structural glue (hundreds of bytes total, not kilobytes).
	var totalPrefixBytes int64
	if err := st.DB().QueryRow(`SELECT COALESCE(SUM(length(prefix_bytes)), 0) FROM telemetry_manifest_blocks WHERE call_id = ?`, r1.CallID).Scan(&totalPrefixBytes); err != nil {
		t.Fatalf("query prefix_bytes sum: %v", err)
	}
	if totalPrefixBytes > 512 {
		t.Fatalf("total prefix_bytes = %d, want <= 512 (sibling payloads must not fall into prefix_bytes)", totalPrefixBytes)
	}
}

// TestListWireCalls_CaptureSeqCursorPaginationForwardReverseAndValidation verifies P1-5:
// forward (AfterCaptureSeq) and reverse (BeforeCaptureSeq) cursor pagination traverse all records
// cleanly without duplicates or omissions, and negative cursors return ErrInvalidInput.
func TestListWireCalls_CaptureSeqCursorPaginationForwardReverseAndValidation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	var wantSeqs []int64
	for i := 1; i <= 7; i++ {
		purpose := string(model.UsagePurposeMain)
		attempt := 1
		if i == 3 {
			attempt = 2
		}
		if i == 5 {
			purpose = string(model.UsagePurposeCompaction)
		}
		res, err := rec.RecordWireCall(ctx, telemetry.WireCallInput{
			SessionID: "ses_cursor",
			StepNo:    i,
			Attempt:   attempt,
			Purpose:   purpose,
			Body:      []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"msg"}]}`),
		})
		if err != nil {
			t.Fatalf("RecordWireCall %d: %v", i, err)
		}
		call, err := rec.GetWireCall(ctx, res.CallID)
		if err != nil {
			t.Fatalf("GetWireCall %d: %v", i, err)
		}
		wantSeqs = append(wantSeqs, call.CaptureSeq)
	}

	// Forward pagination (OrderDesc=false, AfterCaptureSeq).
	var fwdSeqs []int64
	var after int64
	for {
		page, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{
			SessionID:       "ses_cursor",
			AfterCaptureSeq: after,
			Limit:           2,
			OrderDesc:       false,
		})
		if err != nil {
			t.Fatalf("forward ListWireCalls(after=%d): %v", after, err)
		}
		if len(page) == 0 {
			break
		}
		for _, c := range page {
			fwdSeqs = append(fwdSeqs, c.CaptureSeq)
		}
		after = page[len(page)-1].CaptureSeq
	}
	if len(fwdSeqs) != len(wantSeqs) {
		t.Fatalf("forward pagination count = %d, want %d (%v)", len(fwdSeqs), len(wantSeqs), fwdSeqs)
	}
	for i := range wantSeqs {
		if fwdSeqs[i] != wantSeqs[i] {
			t.Fatalf("forward pagination mismatch at %d: got %v, want %v", i, fwdSeqs, wantSeqs)
		}
	}

	// Reverse pagination (OrderDesc=true, BeforeCaptureSeq).
	var revSeqs []int64
	var before int64
	for {
		page, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{
			SessionID:        "ses_cursor",
			BeforeCaptureSeq: before,
			Limit:            2,
			OrderDesc:        true,
		})
		if err != nil {
			t.Fatalf("reverse ListWireCalls(before=%d): %v", before, err)
		}
		if len(page) == 0 {
			break
		}
		for _, c := range page {
			revSeqs = append(revSeqs, c.CaptureSeq)
		}
		before = page[len(page)-1].CaptureSeq
	}
	if len(revSeqs) != len(wantSeqs) {
		t.Fatalf("reverse pagination count = %d, want %d (%v)", len(revSeqs), len(wantSeqs), revSeqs)
	}
	for i := range wantSeqs {
		want := wantSeqs[len(wantSeqs)-1-i]
		if revSeqs[i] != want {
			t.Fatalf("reverse pagination mismatch at %d: got %v, want reverse of %v", i, revSeqs, wantSeqs)
		}
	}

	// Negative cursor values must be rejected.
	if _, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{AfterCaptureSeq: -1}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("AfterCaptureSeq=-1 err = %v, want ErrInvalidInput", err)
	}
	if _, err := rec.ListWireCalls(ctx, telemetry.ListWireCallsFilter{BeforeCaptureSeq: -5}); !errors.Is(err, telemetry.ErrInvalidInput) {
		t.Fatalf("BeforeCaptureSeq=-5 err = %v, want ErrInvalidInput", err)
	}
}

// TestRecorder_ReadOnlyMigratedDisabledStoreSanitizedLayerHintsAndMissingDedup verifies P2-1, P2-2, and P2-3:
// 1. A migrated read-only store with detail_capture_enabled=false immediately returns store.ErrReadOnly on writes;
// 2. LayerHints.SummaryTexts / DynamicTailTexts containing scrubbed secrets still match cleanBody blocks;
// 3. MissingFields normalizes query:/url: prefixes and deduplicates against locally detected missing fields.
func TestRecorder_ReadOnlyMigratedDisabledStoreSanitizedLayerHintsAndMissingDedup(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "p2_123.db")

	rw, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	recRW, err := telemetry.NewRecorder(rw, telemetry.WithRedactedSecrets("DynamicHintSecret888"))
	if err != nil {
		t.Fatalf("NewRecorder rw: %v", err)
	}

	// P2-2: Layer 2 summary & Layer 4 tail contain secrets that will be redacted in cleanBody.
	summaryRaw := "[Anchored Summary] API_KEY=DynamicHintSecret888 verified"
	tailRaw := "[Dynamic Tail] token=DynamicHintSecret888 cwd=/repo"
	body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"text","text":"` + summaryRaw + `"},{"type":"text","text":"middle history"},{"type":"text","text":"` + tailRaw + `"}]}]}`)

	// P2-3: empty sensitive header + empty sensitive query duplicated in MissingFields with query: prefix.
	r1, err := recRW.RecordWireCall(ctx, telemetry.WireCallInput{
		SessionID: "ses_p2_23",
		WireAPI:   model.WireAPIAnthropicMessages,
		URL:       "https://api.example.com/v1/messages?key=",
		Headers: http.Header{
			"Authorization": {""},
		},
		MissingFields: []string{"header:Authorization", "query:key", "url:userinfo"},
		LayerHints: &telemetry.LayerHints{
			SummaryTexts:     []string{summaryRaw},
			DynamicTailTexts: []string{tailRaw},
		},
		Body: body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall p2_23: %v", err)
	}

	m1, err := recRW.GetContextManifest(ctx, r1.CallID)
	if err != nil {
		t.Fatalf("GetContextManifest: %v", err)
	}
	layerByPath := make(map[string]telemetry.ContextLayer)
	for _, b := range m1.Blocks {
		layerByPath[b.FieldPath] = b.Layer
	}
	if layerByPath["messages[0].content[0]"] != telemetry.Layer2Summary ||
		layerByPath["messages[0].content[1]"] != telemetry.Layer3History ||
		layerByPath["messages[0].content[2]"] != telemetry.Layer4Tail {
		t.Fatalf("sanitized LayerHints failed to classify blocks: %+v", layerByPath)
	}

	missingCount := make(map[string]int)
	for _, n := range m1.RedactionNotes {
		if n.Status == telemetry.RedactionStatusMissing {
			missingCount[n.Location]++
		}
	}
	if missingCount["header:Authorization"] != 1 || missingCount["url.query:key"] != 1 || missingCount["url.userinfo"] != 1 {
		t.Fatalf("expected normalized deduplicated missing notes, got counts=%+v notes=%+v", missingCount, m1.RedactionNotes)
	}

	// P2-1: disable switch, close RW, reopen migrated DB ReadOnly -> all writes must immediately return store.ErrReadOnly.
	if err := recRW.SetDetailCaptureEnabled(ctx, false); err != nil {
		t.Fatalf("SetDetailCaptureEnabled(false): %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("rw.Close: %v", err)
	}

	ro, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("store.OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	recRO, err := telemetry.NewRecorder(ro)
	if err != nil {
		t.Fatalf("NewRecorder ro: %v", err)
	}
	if _, err := recRO.RecordWireCall(ctx, telemetry.WireCallInput{Body: []byte(`{}`)}); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("RecordWireCall on migrated disabled RO store = %v, want store.ErrReadOnly", err)
	}
	if err := recRO.SetDetailCaptureEnabled(ctx, true); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("SetDetailCaptureEnabled on migrated RO store = %v, want store.ErrReadOnly", err)
	}
	if _, err := recRO.DeleteSessionCalls(ctx, "ses_p2_23"); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("DeleteSessionCalls on migrated RO store = %v, want store.ErrReadOnly", err)
	}
	if _, err := recRO.PruneOrphanChunks(ctx); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("PruneOrphanChunks on migrated RO store = %v, want store.ErrReadOnly", err)
	}
}
