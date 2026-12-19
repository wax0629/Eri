package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

func TestZeroPlaintextCredentialsAndExplicitAnnotations(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	st, err := store.Open(dbPath, store.WithMigration(telemetry.MigrationNamespace, telemetry.Migrations()))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	explicitSecret := "eri-ultra-custom-secret-998877"
	perCallSecret := "per-call-ephemeral-secret-554433"

	rec, err := telemetry.NewRecorder(st, telemetry.WithRedactedSecrets(explicitSecret))
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	secretsToAssertAbsent := []string{
		"sk-live-openai-9876543210abcdef",
		"sk-ant-api03-anthropicsecret9999",
		"AIzaSyGoogleGeminiKey1234567890abcd",
		"super_secret_cookie_val_xyz",
		"set_cookie_secret_val_abc",
		"proxy_basic_dXNlcjpwYXNzMTIzNDU2",
		"alice-user",
		"topsecret-url-pass",
		"AIzaSyQueryParamKey1234567890abcd",
		"sk-query-apikey-11223344",
		"tok-query-secret-556677",
		"frag-secret-access-token",
		"ghp_GitHubToken1234567890abcdef",
		"AKIAIOSFODNN7EXAMPLE",
		"body-inline-secret-value",
		"meta-secret-val",
		explicitSecret,
		perCallSecret,
		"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",
	}

	headers := http.Header{
		"authorization":       {"Bearer sk-live-openai-9876543210abcdef"},
		"Proxy-Authorization": {"Basic proxy_basic_dXNlcjpwYXNzMTIzNDU2"},
		"x-api-key":           {"sk-ant-api03-anthropicsecret9999"},
		"x-goog-api-key":      {"AIzaSyGoogleGeminiKey1234567890abcd"},
		"Cookie":              {"sid=super_secret_cookie_val_xyz; theme=dark"},
		"Set-Cookie":          {"sid=set_cookie_secret_val_abc; HttpOnly"},
		"X-Empty-Api-Key":     {""},
		"X-Omitted-Token":     {telemetry.MissingAnnotation},
		"X-Already-Redacted":  {telemetry.RedactedValue},
		"X-Custom-Debug":      {"embedded " + explicitSecret + " trace"},
		"Content-Type":        {"application/json"},
	}

	rawURL := "https://alice-user:topsecret-url-pass@generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse&key=AIzaSyQueryParamKey1234567890abcd&api_key=sk-query-apikey-11223344&token=tok-query-secret-556677&secret=#access_token=frag-secret-access-token"

	// Include both plain secrets and a \u0073 JSON unicode-escaped sk- token inside the body.
	rawBody := []byte(`{"model":"gemini-2.5-pro","contents":[{"role":"user","parts":[{"text":"leak ghp_GitHubToken1234567890abcdef and AKIAIOSFODNN7EXAMPLE and \u0073k-live-openai-9876543210abcdef and x-api-key: body-inline-secret-value and ` + explicitSecret + ` and ` + perCallSecret + ` and -----BEGIN RSA PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSj\n-----END RSA PRIVATE KEY-----"}]}]}`)

	res, err := rec.RecordWireCall(context.Background(), telemetry.WireCallInput{
		SessionID: "ses_redact",
		RunID:     "run_redact",
		StepNo:    1,
		Provider:  "google",
		WireAPI:   model.WireAPIGoogleGemini,
		Model:     "gemini-2.5-pro",
		Method:    http.MethodPost,
		URL:       rawURL,
		Headers:   headers,
		Body:      rawBody,
		Metadata: map[string]string{
			"api_key":    "meta-secret-val",
			"auth_token": "",
			"trace_id":   "trc-safe-123",
		},
		MissingFields: []string{"header:X-Auth-Signature"},
		Secrets:       []string{perCallSecret},
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}
	if res.RedactionNoteCount == 0 {
		t.Fatalf("expected non-zero redaction notes")
	}

	reconstructed, err := rec.ReconstructWireCall(context.Background(), res.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall: %v", err)
	}

	// Verify reconstructed headers have explicit [REDACTED] / [MISSING] annotations and preserve non-sensitive headers.
	if got := reconstructed.Headers.Get("Authorization"); got != telemetry.RedactedValue {
		t.Fatalf("Authorization = %q, want %q", got, telemetry.RedactedValue)
	}
	if got := reconstructed.Headers.Get("X-Api-Key"); got != telemetry.RedactedValue {
		t.Fatalf("X-Api-Key = %q, want %q", got, telemetry.RedactedValue)
	}
	if got := reconstructed.Headers.Get("X-Goog-Api-Key"); got != telemetry.RedactedValue {
		t.Fatalf("X-Goog-Api-Key = %q, want %q", got, telemetry.RedactedValue)
	}
	if got := reconstructed.Headers.Get("Cookie"); got != telemetry.RedactedValue {
		t.Fatalf("Cookie = %q, want %q", got, telemetry.RedactedValue)
	}
	if got := reconstructed.Headers.Get("Set-Cookie"); got != telemetry.RedactedValue {
		t.Fatalf("Set-Cookie = %q, want %q", got, telemetry.RedactedValue)
	}
	if got := reconstructed.Headers.Get("X-Empty-Api-Key"); got != telemetry.MissingAnnotation {
		t.Fatalf("X-Empty-Api-Key = %q, want %q", got, telemetry.MissingAnnotation)
	}
	if got := reconstructed.Headers.Get("X-Omitted-Token"); got != telemetry.MissingAnnotation {
		t.Fatalf("X-Omitted-Token = %q, want %q", got, telemetry.MissingAnnotation)
	}
	if got := reconstructed.Headers.Get("X-Already-Redacted"); got != telemetry.RedactedValue {
		t.Fatalf("X-Already-Redacted = %q, want %q", got, telemetry.RedactedValue)
	}
	if got := reconstructed.Headers.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if !strings.Contains(reconstructed.Headers.Get("X-Custom-Debug"), telemetry.RedactedValue) {
		t.Fatalf("X-Custom-Debug = %q, want %q", reconstructed.Headers.Get("X-Custom-Debug"), telemetry.RedactedValue)
	}

	// Verify URL kept alt=sse while redacting userinfo, sensitive query keys, and fragment.
	if !strings.Contains(reconstructed.URL, "alt=sse") {
		t.Fatalf("URL %q lost non-sensitive query param alt=sse", reconstructed.URL)
	}
	for _, wantSubstr := range []string{
		"https://[REDACTED]@",
		"key=[REDACTED]",
		"api_key=[REDACTED]",
		"token=[REDACTED]",
		"secret=[MISSING]",
	} {
		if !strings.Contains(reconstructed.URL, wantSubstr) {
			t.Fatalf("URL %q missing expected annotation %q", reconstructed.URL, wantSubstr)
		}
	}

	// Verify sanitized body remains valid JSON.
	if !json.Valid(reconstructed.Body) {
		t.Fatalf("sanitized body is not valid JSON: %s", reconstructed.Body)
	}

	// Verify explicit RedactionNotes include both redacted and missing entries.
	hasMissingHeader := false
	hasCallerMissing := false
	hasQueryKey := false
	for _, note := range reconstructed.Call.RedactionNotes {
		if note.Location == "header:X-Empty-Api-Key" && note.Status == telemetry.RedactionStatusMissing {
			hasMissingHeader = true
		}
		if note.Location == "header:X-Auth-Signature" && note.Status == telemetry.RedactionStatusMissing {
			hasCallerMissing = true
		}
		if note.Location == "url.query:key" && note.Status == telemetry.RedactionStatusRedacted {
			hasQueryKey = true
		}
	}
	if !hasMissingHeader || !hasCallerMissing || !hasQueryKey {
		t.Fatalf("RedactionNotes missing expected annotations: %+v", reconstructed.Call.RedactionNotes)
	}

	// Verify metadata redaction.
	if reconstructed.Call.Metadata["api_key"] != telemetry.RedactedValue ||
		reconstructed.Call.Metadata["auth_token"] != telemetry.MissingAnnotation ||
		reconstructed.Call.Metadata["trace_id"] != "trc-safe-123" {
		t.Fatalf("unexpected sanitized metadata: %+v", reconstructed.Call.Metadata)
	}

	// Force WAL checkpoint and scan raw SQLite files on disk to prove ZERO plaintext credentials were persisted.
	if _, err := st.DB().Exec(`PRAGMA wal_checkpoint(FULL);`); err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}
	var allDiskBytes bytes.Buffer
	for _, path := range []string{dbPath, dbPath + "-wal"} {
		b, readErr := os.ReadFile(path)
		if readErr == nil {
			allDiskBytes.Write(b)
		}
	}
	diskData := allDiskBytes.Bytes()
	for _, secret := range secretsToAssertAbsent {
		if bytes.Contains(diskData, []byte(secret)) {
			t.Fatalf("SECURITY VIOLATION: plaintext secret %q found in SQLite database files", secret)
		}
		if strings.Contains(reconstructed.URL, secret) || bytes.Contains(reconstructed.Body, []byte(secret)) {
			t.Fatalf("SECURITY VIOLATION: plaintext secret %q found in ReconstructWireCall output", secret)
		}
	}
}

func TestSanitizeBody_ZeroFalsePositivesOnNormalProse(t *testing.T) {
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	body := []byte(`{"model":"gpt-4o","max_tokens":4096,"messages":[{"role":"system","content":"You are a helpful coding assistant."},{"role":"user","content":"Explain basic networking concepts, token limits, and API key best practices without sharing any real key."}]}`)

	res, err := rec.RecordWireCall(context.Background(), telemetry.WireCallInput{
		SessionID: "ses_prose",
		WireAPI:   model.WireAPIOpenAICompletions,
		Model:     "gpt-4o",
		URL:       "https://api.openai.com/v1/chat/completions",
		Headers:   http.Header{"Content-Type": {"application/json"}},
		Body:      body,
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}
	if res.RedactionNoteCount != 0 {
		t.Fatalf("RedactionNoteCount = %d, want 0 for clean prose", res.RedactionNoteCount)
	}

	reconstructed, err := rec.ReconstructWireCall(context.Background(), res.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall: %v", err)
	}
	if !bytes.Equal(reconstructed.Body, body) {
		t.Fatalf("clean prose body was altered:\ngot:  %s\nwant: %s", reconstructed.Body, body)
	}
}

func TestSanitizeEdgeCases_RawBodyInlineAuthAndMalformedURL(t *testing.T) {
	st := openTestStore(t)
	rec, err := telemetry.NewRecorder(st)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}

	rawBody := []byte("Authorization: Bearer raw-bearer-secret-9999\nBasic dXNlcjpwYXNzMTIzNDU2Nzg5MA==\nhttps://bob:bobpass@host.test/p?key=rawquerykey999&api_key=rawapikey888")
	res, err := rec.RecordWireCall(context.Background(), telemetry.WireCallInput{
		URL:     "://malformed-url?key=badurlsecret123",
		Headers: http.Header{"X-Forwarded-Info": {"Bearer header-bearer-secret-7777"}},
		Body:    rawBody,
	})
	if err != nil {
		t.Fatalf("RecordWireCall: %v", err)
	}
	got, err := rec.ReconstructWireCall(context.Background(), res.CallID)
	if err != nil {
		t.Fatalf("ReconstructWireCall: %v", err)
	}
	for _, secret := range []string{
		"raw-bearer-secret-9999",
		"dXNlcjpwYXNzMTIzNDU2Nzg5MA==",
		"bob:bobpass",
		"rawquerykey999",
		"rawapikey888",
		"badurlsecret123",
		"header-bearer-secret-7777",
	} {
		if strings.Contains(got.URL, secret) ||
			strings.Contains(got.Headers.Get("X-Forwarded-Info"), secret) ||
			bytes.Contains(got.Body, []byte(secret)) {
			t.Fatalf("secret %q leaked in edge-case sanitization", secret)
		}
	}

	// Verify Clone deep-copy isolation on returned structs.
	cloned := got.Clone()
	cloned.Body[0] = 'Z'
	cloned.Headers.Set("X-Forwarded-Info", "mutated")
	cloned.Manifest.Blocks[0].Label = "mutated"
	if got.Body[0] == 'Z' || got.Headers.Get("X-Forwarded-Info") == "mutated" || got.Manifest.Blocks[0].Label == "mutated" {
		t.Fatalf("ReconstructedWireCall.Clone aliased caller memory")
	}
	chunk, err := rec.GetChunk(context.Background(), got.Manifest.Blocks[0].ContentHash)
	if err != nil {
		t.Fatalf("GetChunk: %v", err)
	}
	chunkClone := chunk.Clone()
	chunkClone.Body[0] = 'Q'
	if chunk.Body[0] == 'Q' {
		t.Fatalf("ContentChunk.Clone aliased caller memory")
	}
}
