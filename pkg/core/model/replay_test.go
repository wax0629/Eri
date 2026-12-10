package model_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
)

type blockingProvider struct {
	name      string
	emitFirst bool
	started   chan struct{}
	stop      <-chan struct{}
	once      sync.Once
}

func (b *blockingProvider) Name() string { return b.name }

func (b *blockingProvider) Stream(_ context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	ch := make(chan model.StreamEvent)
	b.once.Do(func() {
		if b.started != nil {
			close(b.started)
		}
	})
	// Intentionally blocks without responding to ctx so tests prove RecordingProvider
	// never leaks goroutines on unresponsive upstreams; closed on test cleanup via b.stop.
	go func() {
		if b.emitFirst {
			select {
			case ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "partial-before-hang"}:
			case <-b.stop:
				return
			}
		}
		<-b.stop
	}()
	return ch, nil
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write(_ []byte) (int, error) {
	return 0, f.err
}

func collectEvents(t *testing.T, ch <-chan model.StreamEvent) []model.StreamEvent {
	t.Helper()
	var out []model.StreamEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func assertChannelClosedPromptly(t *testing.T, ch <-chan model.StreamEvent, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-timer.C:
			t.Fatalf("stream channel did not close within %v after cancel", timeout)
		}
	}
}

func TestRecordingAndReplayRoundtrip(t *testing.T) {
	t.Parallel()

	spec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-sonnet-4-5")
	spec.BaseURL = "https://api.anthropic.com/v1"
	spec.Compat = &model.CompatConfig{Headers: map[string]string{"Anthropic-Version": "2023-06-01"}}

	usage1 := testkit.UsageWithCache(2000, 80000, 10000, 350, 120)
	usage2 := testkit.UsageNoCache(1500, 420, 0)

	turn1Events := []model.StreamEvent{
		{Type: model.StreamEventThinkingDelta, Delta: "plan step 1"},
		{Type: model.StreamEventThinkingSignature, Signature: "sig_ant_01"},
		{Type: model.StreamEventTextDelta, Delta: "Checking file <go.mod> & deps..."},
		{Type: model.StreamEventToolUseStart, ToolUseID: "call_1", ToolName: "read", ThoughtSignature: "gem_sig_1"},
		{Type: model.StreamEventToolUseDelta, ToolUseID: "call_1", Delta: `{"path":"go.mod"}`},
		{Type: model.StreamEventToolUseEnd, ToolUseID: "call_1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"go.mod"}`)},
		{Type: model.StreamEventUsage, Usage: usage1},
		{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse, Usage: usage1},
	}
	turn2Events := []model.StreamEvent{
		{Type: model.StreamEventTextDelta, Delta: "All checks pass."},
		{Type: model.StreamEventUsage, Usage: usage2},
		{Type: model.StreamEventDone, StopReason: model.StopReasonStop, Usage: usage2},
	}

	upstreamErr := errors.New("HTTP 429 rate limited before first token")
	script := []model.ReplayTurn{
		{Events: turn1Events},
		{Events: turn2Events},
		{Err: upstreamErr},
	}

	fixedNow := time.Date(2026, 12, 10, 1, 56, 0, 0, time.UTC)
	req1 := &model.GenerateRequest{
		Model:         spec,
		System:        "You are Eri.",
		Messages:      []model.Message{testkit.UserText("check go.mod")},
		Tools:         []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ThinkingLevel: model.ThinkingLevelMedium,
		MaxTokens:     2048,
		Temperature:   testkit.Ptr(0.0),
		StopSequences: []string{"</done>"},
		Metadata:      map[string]string{model.MetadataKeyPurpose: string(model.UsagePurposeMain), "run_id": "run_1"},
	}
	req2 := &model.GenerateRequest{
		Model:    spec,
		Messages: []model.Message{testkit.UserText("check go.mod"), testkit.ToolResultMsg(testkit.ToolResultBlock("call_1", "read", "module eri"))},
	}

	// 1. Record via io.Writer AND via private file (0600).
	var buf bytes.Buffer
	recPath := filepath.Join(t.TempDir(), "replays", "session.jsonl")

	base := model.NewReplayProvider(script, model.WithReplayName("anthropic"))
	fileRec, err := model.NewRecordingProviderFile(base, recPath, model.WithRecordingClock(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("NewRecordingProviderFile error: %v", err)
	}
	rec, err := model.NewRecordingProvider(fileRec, &buf, model.WithRecordingClock(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("NewRecordingProvider error: %v", err)
	}
	if rec.Name() != "anthropic" {
		t.Fatalf("RecordingProvider.Name() = %q, want anthropic", rec.Name())
	}

	ctx := context.Background()
	ch1, err := rec.Stream(ctx, req1)
	if err != nil {
		t.Fatalf("turn 1 Stream error: %v", err)
	}
	live1 := collectEvents(t, ch1)
	if !reflect.DeepEqual(live1, turn1Events) {
		t.Fatalf("turn 1 passthrough mismatch:\n got: %#v\nwant: %#v", live1, turn1Events)
	}

	ch2, err := rec.Stream(ctx, req2)
	if err != nil {
		t.Fatalf("turn 2 Stream error: %v", err)
	}
	live2 := collectEvents(t, ch2)
	if !reflect.DeepEqual(live2, turn2Events) {
		t.Fatalf("turn 2 passthrough mismatch:\n got: %#v\nwant: %#v", live2, turn2Events)
	}

	if _, err := rec.Stream(ctx, req2); !errors.Is(err, upstreamErr) {
		t.Fatalf("turn 3 Stream err = %v, want %v", err, upstreamErr)
	}
	if err := rec.WriteError(); err != nil {
		t.Fatalf("RecordingProvider.WriteError() = %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("RecordingProvider.Close() = %v", err)
	}
	if err := fileRec.Close(); err != nil {
		t.Fatalf("file RecordingProvider.Close() = %v", err)
	}
	// Closing twice is a safe no-op.
	if err := fileRec.Close(); err != nil {
		t.Fatalf("second Close() = %v", err)
	}

	assertMode0600OnUnix(t, recPath)
	diskBytes, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("os.ReadFile(%s) error: %v", recPath, err)
	}
	if string(diskBytes) != buf.String() {
		t.Fatalf("file JSONL differs from writer JSONL:\nfile:\n%s\nwriter:\n%s", diskBytes, buf.String())
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("recorded JSONL line count = %d, want 3:\n%s", len(lines), buf.String())
	}
	if strings.Contains(buf.String(), `\u003c`) {
		t.Fatalf("JSONL unexpectedly HTML-escaped angle brackets:\n%s", buf.String())
	}

	// 2. Replay from JSONL file and verify exact Usage, StopReason, Events, and Request metadata.
	parsedTurns, err := model.ReadReplayFile(recPath)
	if err != nil {
		t.Fatalf("ReadReplayFile error: %v", err)
	}
	if len(parsedTurns) != 3 || parsedTurns[0].Request == nil || parsedTurns[0].Request.SystemBytes != len(req1.System) {
		t.Fatalf("parsedTurns[0] unexpected: %#v", parsedTurns)
	}
	if len(parsedTurns[0].Request.ToolNames) != 1 || parsedTurns[0].Request.ToolNames[0] != "read" {
		t.Fatalf("parsedTurns[0].Request.ToolNames = %#v, want [read]", parsedTurns[0].Request.ToolNames)
	}
	if parsedTurns[0].Turn != 1 || parsedTurns[1].Turn != 2 || parsedTurns[2].Turn != 3 {
		t.Fatalf("turn numbers = [%d, %d, %d], want [1, 2, 3]", parsedTurns[0].Turn, parsedTurns[1].Turn, parsedTurns[2].Turn)
	}

	replayer, err := model.NewReplayProviderFromFile(recPath, model.WithReplayName("offline-replay"))
	if err != nil {
		t.Fatalf("NewReplayProviderFromFile error: %v", err)
	}
	if replayer.Name() != "offline-replay" || replayer.Remaining() != 3 {
		t.Fatalf("replayer Name=%q Remaining=%d", replayer.Name(), replayer.Remaining())
	}

	rCh1, err := replayer.Stream(ctx, req1)
	if err != nil {
		t.Fatalf("replay turn 1 error: %v", err)
	}
	got1 := collectEvents(t, rCh1)
	if !reflect.DeepEqual(got1, turn1Events) {
		t.Fatalf("replay turn 1 mismatch:\n got: %#v\nwant: %#v", got1, turn1Events)
	}

	// Mutating returned event slices/pointers must not corrupt internal replay script.
	got1[5].ToolInput[2] = 'X'
	got1[6].Usage.UncachedInputTokens = 999999

	rCh2, err := replayer.Stream(ctx, req2)
	if err != nil {
		t.Fatalf("replay turn 2 error: %v", err)
	}
	got2 := collectEvents(t, rCh2)
	if !reflect.DeepEqual(got2, turn2Events) {
		t.Fatalf("replay turn 2 mismatch:\n got: %#v\nwant: %#v", got2, turn2Events)
	}

	if _, err := replayer.Stream(ctx, req2); !errors.Is(err, model.ErrReplayStreamError) || !strings.Contains(err.Error(), upstreamErr.Error()) {
		t.Fatalf("replay turn 3 err = %v, want ErrReplayStreamError wrapping %q", err, upstreamErr.Error())
	}
	if replayer.Remaining() != 0 {
		t.Fatalf("Remaining() after 3 turns = %d, want 0", replayer.Remaining())
	}
	if _, err := replayer.Stream(ctx, req1); !errors.Is(err, model.ErrReplayExhausted) {
		t.Fatalf("exhausted Stream err = %v, want ErrReplayExhausted", err)
	}

	calls := replayer.Calls()
	if len(calls) != 3 || calls[0].TurnIndex != 0 || calls[2].TurnIndex != 2 {
		t.Fatalf("Calls() = %#v, want 3 recorded invocations", calls)
	}

	// Reset allows clean replay without corrupted bytes from earlier mutation.
	replayer.Reset()
	if replayer.Remaining() != 3 || len(replayer.Calls()) != 0 {
		t.Fatalf("after Reset: Remaining=%d Calls=%d", replayer.Remaining(), len(replayer.Calls()))
	}
	rCh1Again, err := replayer.Stream(ctx, req1)
	if err != nil {
		t.Fatalf("post-reset turn 1 error: %v", err)
	}
	got1Again := collectEvents(t, rCh1Again)
	if !reflect.DeepEqual(got1Again, turn1Events) {
		t.Fatalf("replay mutated across Reset():\n got: %#v\nwant: %#v", got1Again, turn1Events)
	}

	// Reader constructor + loop mode.
	loopReplay, err := model.NewReplayProviderFromReader(strings.NewReader(lines[1]+"\n"), model.WithReplayLoop(true))
	if err != nil {
		t.Fatalf("NewReplayProviderFromReader error: %v", err)
	}
	for i := range 3 {
		ch, err := loopReplay.Stream(ctx, nil)
		if err != nil {
			t.Fatalf("loop iteration %d error: %v", i, err)
		}
		if got := collectEvents(t, ch); !reflect.DeepEqual(got, turn2Events) {
			t.Fatalf("loop iteration %d events = %#v, want %#v", i, got, turn2Events)
		}
	}
}

func TestRecordingMandatoryRedaction(t *testing.T) {
	t.Parallel()

	const (
		bearerSecret    = "sk-proj-canary-bearer-secret-01"
		basicSecret     = "dXNlcjpzZWNyZXQtcGFzc3dvcmQ="
		apiKeySecret    = "sk-ant-api03-canary-key-02"
		googKeySecret   = "AIzaSyCanaryGeminiKey1234567890"
		customHdrSecret = "custom-header-secret-03"
		cookieSecret    = "session=canary-cookie-secret-04"
		urlPassSecret   = "canary-url-password-05"
		urlQuerySecret  = "canary-query-token-06"
		urlFragSecret   = "canary-fragment-token-07"
		metaSecret      = "canary-meta-secret-08"
		metaPrefSecret  = "sk-proj-canary-meta-prefix-09"
		systemCanary    = "CANARY-SYSTEM-PROMPT-SECRET-10"
		messageCanary   = "CANARY-MESSAGE-SECRET-11"
		explicitSecret  = "explicit-runtime-secret-12"
		errBearerSecret = "sk-live-canary-error-secret-13"
	)

	spec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5.6-sol")
	spec.BaseURL = "https://relayuser:" + urlPassSecret + "@relay.example.com/v1?key=" + googKeySecret + "&access_token=" + urlQuerySecret + "&alt=sse#access_token=" + urlFragSecret
	spec.Compat = &model.CompatConfig{
		Headers: map[string]string{
			"Authorization":       "Bearer " + bearerSecret,
			"Proxy-Authorization": "Basic " + basicSecret,
			"x-api-key":           apiKeySecret,
			"x-goog-api-key":      googKeySecret,
			"Api-Key":             apiKeySecret,
			"X-Auth-Token":        customHdrSecret,
			"Cookie":              cookieSecret,
			"X-Opaque-Header":     "Bearer " + bearerSecret,
			"X-Relay-Version":     "v2",
		},
	}

	req := &model.GenerateRequest{
		Model:    spec,
		System:   systemCanary,
		Messages: []model.Message{testkit.UserText(messageCanary)},
		Metadata: map[string]string{
			"api_key":        metaSecret,
			"authorization":  "Bearer " + bearerSecret,
			"access_token":   metaSecret,
			"custom_payload": metaPrefSecret,
			"purpose":        "main",
			"run_id":         "run_redaction",
			"max_tokens":     "4096",
			"author":         "eri",
		},
	}

	script := []model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "leaked=" + explicitSecret},
				{Type: model.StreamEventError, Error: "GET https://u:" + urlPassSecret + "@relay.example.com?key=" + googKeySecret + " failed: Authorization: Bearer " + errBearerSecret + ", x-api-key=" + apiKeySecret + ", secret=" + explicitSecret},
			},
		},
		{
			Err: errors.New("dial failed: Authorization: Bearer " + errBearerSecret + "; token=" + metaSecret + "; " + googKeySecret),
		},
	}

	var buf bytes.Buffer
	rec, err := model.NewRecordingProvider(
		model.NewReplayProvider(script),
		&buf,
		model.WithRedactedSecrets(explicitSecret),
	)
	if err != nil {
		t.Fatalf("NewRecordingProvider error: %v", err)
	}

	ch, err := rec.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("turn 1 Stream error: %v", err)
	}
	_ = collectEvents(t, ch)

	if _, err := rec.Stream(context.Background(), req); err == nil {
		t.Fatal("turn 2 expected upstream error")
	}

	raw := buf.String()
	canaries := []string{
		bearerSecret, basicSecret, apiKeySecret, googKeySecret,
		customHdrSecret, cookieSecret, urlPassSecret, urlQuerySecret,
		urlFragSecret, metaSecret, metaPrefSecret, systemCanary,
		messageCanary, explicitSecret, errBearerSecret, "relayuser",
	}
	for _, secret := range canaries {
		if strings.Contains(raw, secret) {
			t.Fatalf("recorded JSONL leaked sensitive value %q:\n%s", secret, raw)
		}
	}

	turns, err := model.ParseReplayJSONL(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParseReplayJSONL error: %v", err)
	}
	if len(turns) != 2 || turns[0].Request == nil {
		t.Fatalf("parsed turns unexpected: %#v", turns)
	}

	gotReq := turns[0].Request
	for _, hdr := range []string{"Authorization", "Proxy-Authorization", "x-api-key", "x-goog-api-key", "Api-Key", "X-Auth-Token", "Cookie", "X-Opaque-Header"} {
		if gotReq.Headers[hdr] != "[REDACTED]" {
			t.Errorf("Headers[%q] = %q, want [REDACTED]", hdr, gotReq.Headers[hdr])
		}
	}
	if gotReq.Headers["X-Relay-Version"] != "v2" {
		t.Errorf("non-sensitive Header X-Relay-Version = %q, want v2", gotReq.Headers["X-Relay-Version"])
	}

	for _, key := range []string{"api_key", "authorization", "access_token", "custom_payload"} {
		if gotReq.Metadata[key] != "[REDACTED]" {
			t.Errorf("Metadata[%q] = %q, want [REDACTED]", key, gotReq.Metadata[key])
		}
	}
	for safeKey, wantVal := range map[string]string{
		"purpose":    "main",
		"run_id":     "run_redaction",
		"max_tokens": "4096",
		"author":     "eri",
	} {
		if gotReq.Metadata[safeKey] != wantVal {
			t.Errorf("safe Metadata[%q] = %q, want %q", safeKey, gotReq.Metadata[safeKey], wantVal)
		}
	}

	if !strings.Contains(gotReq.BaseURL, "alt=sse") || !strings.Contains(gotReq.BaseURL, "key=REDACTED") || strings.Contains(gotReq.BaseURL, "@") {
		t.Errorf("sanitized BaseURL = %q, want userinfo stripped, alt=sse kept, key=REDACTED", gotReq.BaseURL)
	}
	if turns[1].StreamError == "" || !strings.Contains(turns[1].StreamError, "[REDACTED]") {
		t.Errorf("sanitized StreamError = %q, want redacted placeholder", turns[1].StreamError)
	}

	// File-backed recording rejects symlinks and supports append mode.
	dir := t.TempDir()
	target := filepath.Join(dir, "target.jsonl")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.jsonl")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := model.NewRecordingProviderFile(model.NewReplayProvider(nil), link); !errors.Is(err, model.ErrInsecureCredentialFile) {
			t.Fatalf("NewRecordingProviderFile(symlink) err = %v, want ErrInsecureCredentialFile", err)
		}
	}

	appendPath := filepath.Join(dir, "append.jsonl")
	for _, text := range []string{"turn-a", "turn-b"} {
		p := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: text},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}})
		recFile, err := model.NewRecordingProviderFile(p, appendPath, model.WithRecordingAppend())
		if err != nil {
			t.Fatalf("NewRecordingProviderFile(append) error: %v", err)
		}
		ch, err := recFile.Stream(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = collectEvents(t, ch)
		if err := recFile.Close(); err != nil {
			t.Fatal(err)
		}
	}
	appended, err := model.ReadReplayFile(appendPath)
	if err != nil || len(appended) != 2 {
		t.Fatalf("ReadReplayFile(append) = (%d turns, err=%v), want 2 turns", len(appended), err)
	}
}

func TestReplayFaultInjection(t *testing.T) {
	t.Parallel()

	sentinelErr := errors.New("simulated 503 upstream unavailable")

	cases := []struct {
		name           string
		turn           model.ReplayTurn
		wantStreamErr  error
		wantEventsLen  int
		wantLastType   model.StreamEventType
		wantStopReason model.StopReason
	}{
		{
			name:          "pre-first-token error via Err",
			turn:          model.ReplayTurn{Err: sentinelErr},
			wantStreamErr: sentinelErr,
		},
		{
			name:          "pre-first-token error via StreamError string",
			turn:          model.ReplayTurn{StreamError: "upstream 429"},
			wantStreamErr: model.ErrReplayStreamError,
		},
		{
			name: "pre-first-token StreamEventError",
			turn: model.ReplayTurn{
				Events: []model.StreamEvent{{Type: model.StreamEventError, Error: "model overloaded"}},
			},
			wantEventsLen: 1,
			wantLastType:  model.StreamEventError,
		},
		{
			name: "mid-stream disconnect via CutAfter",
			turn: model.ReplayTurn{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "chunk 1"},
					{Type: model.StreamEventTextDelta, Delta: "chunk 2"},
					{Type: model.StreamEventTextDelta, Delta: "chunk 3"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
				CutAfter: 2,
			},
			wantEventsLen: 2,
			wantLastType:  model.StreamEventTextDelta,
		},
		{
			name: "mid-stream disconnect with StreamEventError",
			turn: model.ReplayTurn{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "partial"},
					{Type: model.StreamEventError, Error: "unexpected EOF"},
				},
			},
			wantEventsLen: 2,
			wantLastType:  model.StreamEventError,
		},
		{
			name: "length truncation with incomplete tool call (no tool_use_end)",
			turn: model.ReplayTurn{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "Let me edit..."},
					{Type: model.StreamEventToolUseStart, ToolUseID: "call_trunc", ToolName: "write"},
					{Type: model.StreamEventToolUseDelta, ToolUseID: "call_trunc", Delta: `{"path":"a.go","content":"incompl`},
					{Type: model.StreamEventDone, StopReason: model.StopReasonLength, Usage: testkit.UsageNoCache(500, 4096, 0)},
				},
			},
			wantEventsLen:  4,
			wantLastType:   model.StreamEventDone,
			wantStopReason: model.StopReasonLength,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rp := model.NewReplayProvider([]model.ReplayTurn{tc.turn})
			ch, err := rp.Stream(context.Background(), &model.GenerateRequest{})
			if tc.wantStreamErr != nil {
				if !errors.Is(err, tc.wantStreamErr) {
					t.Fatalf("Stream() err = %v, want %v", err, tc.wantStreamErr)
				}
				if ch != nil {
					t.Fatal("expected nil channel on pre-stream error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Stream() unexpected error: %v", err)
			}
			events := collectEvents(t, ch)
			if len(events) != tc.wantEventsLen {
				t.Fatalf("len(events) = %d, want %d (%#v)", len(events), tc.wantEventsLen, events)
			}
			last := events[len(events)-1]
			if last.Type != tc.wantLastType || last.StopReason != tc.wantStopReason {
				t.Fatalf("last event = %#v, want type=%q stop=%q", last, tc.wantLastType, tc.wantStopReason)
			}
		})
	}

	// Verify delay injection actually elapses when not canceled.
	rp := model.NewReplayProvider(
		[]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "a"},
				{Type: model.StreamEventTextDelta, Delta: "b"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}},
		model.WithInitialDelay(15*time.Millisecond),
		model.WithEventDelay(15*time.Millisecond),
	)
	start := time.Now()
	ch, err := rp.Stream(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	events := collectEvents(t, ch)
	if len(events) != 3 {
		t.Fatalf("delayed replay events = %d, want 3", len(events))
	}
	if elapsed := time.Since(start); elapsed < 35*time.Millisecond {
		t.Fatalf("delayed replay finished too fast (%v), want >= 35ms", elapsed)
	}
}

func TestReplayAndRecordingCancelAndConcurrencyRace(t *testing.T) {
	t.Parallel()

	t.Run("pre-canceled context does not consume turn", func(t *testing.T) {
		t.Parallel()
		rp := model.NewReplayProvider([]model.ReplayTurn{
			{Events: []model.StreamEvent{{Type: model.StreamEventDone, StopReason: model.StopReasonStop}}},
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := rp.Stream(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stream(canceled) err = %v, want context.Canceled", err)
		}
		if rp.Remaining() != 1 {
			t.Fatalf("Remaining() = %d, want 1", rp.Remaining())
		}
	})

	t.Run("cancel during initial delay on pre-stream error", func(t *testing.T) {
		t.Parallel()
		rp := model.NewReplayProvider([]model.ReplayTurn{
			{Err: errors.New("delayed error"), InitialDelay: 5 * time.Second},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := rp.Stream(ctx, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stream() err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("cancel during initial delay took %v", elapsed)
		}
	})

	t.Run("cancel mid-stream stops ReplayProvider promptly", func(t *testing.T) {
		t.Parallel()
		rp := model.NewReplayProvider(
			[]model.ReplayTurn{{
				Events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "first"},
					{Type: model.StreamEventTextDelta, Delta: "second-never-sent"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				},
			}},
			model.WithEventDelay(5*time.Second),
		)
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := rp.Stream(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}

		ev, ok := <-ch
		if !ok || ev.Delta != "first" {
			t.Fatalf("first event = (%#v, ok=%v), want delta=first", ev, ok)
		}
		cancel()
		assertChannelClosedPromptly(t, ch, time.Second)
	})

	t.Run("RecordingProvider cancels cleanly against hanging upstream and flushes partial events", func(t *testing.T) {
		t.Parallel()
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })

		bp := &blockingProvider{name: "hanging", emitFirst: true, started: make(chan struct{}), stop: stop}
		var buf bytes.Buffer
		rec, err := model.NewRecordingProvider(bp, &buf)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		ch, err := rec.Stream(ctx, &model.GenerateRequest{Model: testkit.Spec("p", model.WireAPIOpenAICompletions, "m")})
		if err != nil {
			t.Fatal(err)
		}

		<-bp.started
		ev, ok := <-ch
		if !ok || ev.Delta != "partial-before-hang" {
			t.Fatalf("received event = (%#v, ok=%v)", ev, ok)
		}
		cancel()
		assertChannelClosedPromptly(t, ch, time.Second)

		// Channel closure happens-after JSONL write, so reading buf here is race-free.
		turns, err := model.ParseReplayJSONL(strings.NewReader(buf.String()))
		if err != nil || len(turns) != 1 || len(turns[0].Events) != 1 {
			t.Fatalf("recorded partial turn = (%#v, err=%v), want 1 turn with 1 partial event", turns, err)
		}

		// Also verify immediate cancel before upstream emits any event.
		bpQuiet := &blockingProvider{name: "quiet-hanging", emitFirst: false, started: make(chan struct{}), stop: stop}
		var quietBuf bytes.Buffer
		recQuiet, err := model.NewRecordingProvider(bpQuiet, &quietBuf)
		if err != nil {
			t.Fatal(err)
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		ch2, err := recQuiet.Stream(ctx2, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-bpQuiet.started
		cancel2()
		assertChannelClosedPromptly(t, ch2, time.Second)
	})

	t.Run("concurrent RecordingProvider and ReplayProvider streams under race", func(t *testing.T) {
		t.Parallel()
		const workers = 12
		loopTurns := []model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "concurrent-ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop, Usage: testkit.UsageNoCache(10, 5, 0)},
			},
		}}

		rp := model.NewReplayProvider(loopTurns, model.WithReplayLoop(true))
		var buf bytes.Buffer
		rec, err := model.NewRecordingProvider(rp, &buf)
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				req := &model.GenerateRequest{
					Model:    testkit.Spec("replay", model.WireAPIOpenAICompletions, "m"),
					Messages: []model.Message{testkit.UserText("ping")},
					Metadata: map[string]string{"worker": string(rune('a' + id))},
				}
				ch, err := rec.Stream(context.Background(), req)
				if err != nil {
					errCh <- err
					return
				}
				var count int
				for range ch {
					count++
				}
				if count != 2 {
					errCh <- errors.New("unexpected event count")
				}
			}(i)
		}
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("concurrent stream error: %v", err)
		}
		turns, err := model.ParseReplayJSONL(strings.NewReader(buf.String()))
		if err != nil || len(turns) != workers {
			t.Fatalf("concurrent recorded turns = (%d, err=%v), want %d", len(turns), err, workers)
		}
		if got := len(rp.Calls()); got != workers {
			t.Fatalf("ReplayProvider.Calls() len = %d, want %d", got, workers)
		}
	})

	t.Run("write error propagates to WriteError and Close", func(t *testing.T) {
		t.Parallel()
		diskErr := errors.New("disk full")
		rec, err := model.NewRecordingProvider(
			model.NewReplayProvider([]model.ReplayTurn{{
				Events: []model.StreamEvent{{Type: model.StreamEventDone, StopReason: model.StopReasonStop}},
			}}),
			failingWriter{err: diskErr},
		)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := rec.Stream(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = collectEvents(t, ch)
		if !errors.Is(rec.WriteError(), diskErr) {
			t.Fatalf("WriteError() = %v, want %v", rec.WriteError(), diskErr)
		}
		if !errors.Is(rec.Close(), diskErr) {
			t.Fatalf("Close() = %v, want %v", rec.Close(), diskErr)
		}
	})
}

// Intentionally not t.Parallel() so sibling parallel tests do not skew runtime.NumGoroutine().
func TestNoGoroutineLeakOnCancel(t *testing.T) {
	// Warm up runtime and establish baseline.
	runtime.GC()
	baseline := runtime.NumGoroutine()

	const iterations = 25
	for range iterations {
		// Scenario 1: consumer drops unbuffered channel and cancels immediately.
		rp1 := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "never-read"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}})
		ctx1, cancel1 := context.WithCancel(context.Background())
		ch1, err := rp1.Stream(ctx1, nil)
		if err != nil {
			t.Fatal(err)
		}
		cancel1()
		assertChannelClosedPromptly(t, ch1, time.Second)

		// Scenario 2: canceled during InitialDelay.
		rp2 := model.NewReplayProvider([]model.ReplayTurn{{
			InitialDelay: 5 * time.Second,
			Events:       []model.StreamEvent{{Type: model.StreamEventDone, StopReason: model.StopReasonStop}},
		}})
		ctx2, cancel2 := context.WithCancel(context.Background())
		ch2, err := rp2.Stream(ctx2, nil)
		if err != nil {
			t.Fatal(err)
		}
		cancel2()
		assertChannelClosedPromptly(t, ch2, time.Second)

		// Scenario 3: RecordingProvider canceled mid-stream during EventDelay.
		rp3 := model.NewReplayProvider([]model.ReplayTurn{{
			EventDelay: 5 * time.Second,
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "first"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		}})
		var buf bytes.Buffer
		rec, err := model.NewRecordingProvider(rp3, &buf)
		if err != nil {
			t.Fatal(err)
		}
		ctx3, cancel3 := context.WithCancel(context.Background())
		ch3, err := rec.Stream(ctx3, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-ch3
		cancel3()
		assertChannelClosedPromptly(t, ch3, time.Second)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.Gosched()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d, current=%d", baseline, runtime.NumGoroutine())
}

func TestReplayJSONLValidationAndNilGuards(t *testing.T) {
	t.Parallel()

	// Large JSONL line > 64 KiB (bufio default) must parse cleanly.
	hugeText := strings.Repeat("x", 128*1024)
	hugeTurn := model.ReplayTurn{
		Version: model.CurrentReplayVersion,
		Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: hugeText},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		},
	}
	var hugeBuf bytes.Buffer
	enc := json.NewEncoder(&hugeBuf)
	if err := enc.Encode(hugeTurn); err != nil {
		t.Fatal(err)
	}
	parsedHuge, err := model.ParseReplayJSONL(strings.NewReader("\n  \n" + hugeBuf.String() + "\n"))
	if err != nil || len(parsedHuge) != 1 || parsedHuge[0].Events[0].Delta != hugeText {
		t.Fatalf("large JSONL roundtrip failed: len=%d err=%v", len(parsedHuge), err)
	}

	invalidInputs := []struct {
		name  string
		input string
	}{
		{name: "malformed json", input: "{bad json"},
		{name: "top level null", input: "null\n"},
		{name: "top level array", input: "[]\n"},
		{name: "unsupported version", input: `{"version":99,"events":[]}`},
		{name: "negative cut_after", input: `{"version":1,"cut_after":-1}`},
		{name: "negative initial delay", input: `{"version":1,"initial_delay_ns":-5}`},
		{name: "invalid event type", input: `{"version":1,"events":[{"type":"bogus"}]}`},
		{name: "invalid stop reason", input: `{"version":1,"events":[{"type":"done","stop_reason":"bogus"}]}`},
		{name: "invalid usage", input: `{"version":1,"events":[{"type":"usage","usage":{"uncached_input_tokens":-1}}]}`},
	}
	for _, tc := range invalidInputs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := model.ParseReplayJSONL(strings.NewReader(tc.input)); !errors.Is(err, model.ErrInvalidReplayRecord) {
				t.Fatalf("ParseReplayJSONL(%s) err = %v, want ErrInvalidReplayRecord", tc.name, err)
			}
		})
	}

	if _, err := model.ParseReplayJSONL(nil); !errors.Is(err, model.ErrInvalidReplayRecord) {
		t.Fatalf("ParseReplayJSONL(nil) err = %v, want ErrInvalidReplayRecord", err)
	}
	if _, err := model.ReadReplayFile(""); !errors.Is(err, model.ErrInvalidReplayRecord) {
		t.Fatalf("ReadReplayFile(\"\") err = %v, want ErrInvalidReplayRecord", err)
	}
	if _, err := model.NewReplayProviderFromFile(filepath.Join(t.TempDir(), "missing.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewReplayProviderFromFile(missing) err = %v, want os.ErrNotExist", err)
	}

	validUpstream := model.NewReplayProvider(nil)
	if _, err := model.NewRecordingProvider(nil, io.Discard); !errors.Is(err, model.ErrNilUpstreamProvider) {
		t.Fatalf("NewRecordingProvider(nil, w) err = %v", err)
	}
	if _, err := model.NewRecordingProvider(validUpstream, nil); !errors.Is(err, model.ErrNilReplayWriter) {
		t.Fatalf("NewRecordingProvider(p, nil) err = %v", err)
	}
	if _, err := model.NewRecordingProviderFile(nil, filepath.Join(t.TempDir(), "a.jsonl")); !errors.Is(err, model.ErrNilUpstreamProvider) {
		t.Fatalf("NewRecordingProviderFile(nil, path) err = %v", err)
	}
	if _, err := model.NewRecordingProviderFile(validUpstream, ""); !errors.Is(err, model.ErrInvalidReplayRecord) {
		t.Fatalf("NewRecordingProviderFile(p, \"\") err = %v", err)
	}
}
