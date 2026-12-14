package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestThinkingLevelPriorityClampingCoalescingAndSteer(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	reasoningSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-reason")
	reasoningSpec.Reasoning = true
	reasoningSpec.DefaultThinking = model.ThinkingLevelMedium
	reasoningSpec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:    "disabled",
		model.ThinkingLevelLow:    "low",
		model.ThinkingLevelMedium: "medium",
		model.ThinkingLevelHigh:   "high",
	})

	plainSpec := testkit.Spec("anthropic", model.WireAPIAnthropicMessages, "claude-plain")
	plainSpec.Reasoning = false
	plainSpec.DefaultThinking = model.ThinkingLevelOff

	var (
		mu       sync.Mutex
		observed []model.ThinkingLevel
		step1Ch  = make(chan struct{})
		release1 = make(chan struct{})
		holdOnce sync.Once
	)
	holdStep := false

	prov := &funcStreamProvider{
		name: "thinking-capture",
		streamFn: func(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			observed = append(observed, req.ThinkingLevel)
			shouldHold := holdStep
			mu.Unlock()

			ch := make(chan model.StreamEvent, 4)
			go func() {
				defer close(ch)
				if shouldHold {
					holdOnce.Do(func() {
						close(step1Ch)
						select {
						case <-release1:
						case <-ctx.Done():
						}
					})
				}
				ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "ok"}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
			}()
			return ch, nil
		},
	}

	rt := newTestRuntime(t,
		core.WithDefaultModel("anthropic/claude-reason"),
		core.WithModelSpec("anthropic/claude-reason", reasoningSpec),
		core.WithModelSpec("anthropic/claude-plain", plainSpec),
		core.WithProvider("anthropic", prov),
		core.WithPollInterval(10*time.Millisecond),
	)
	mustStartScheduler(t, rt)

	waitRuns := func(sessionID string, wantCount int) []store.Run {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			runs, err := rt.Store().ListRuns(ctx, sessionID)
			if err != nil {
				t.Fatalf("ListRuns(%s): %v", sessionID, err)
			}
			if len(runs) >= wantCount && runs[wantCount-1].Status == store.RunStatusCompleted {
				return runs
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d completed runs on %s", wantCount, sessionID)
		return nil
	}

	// 1. Validation rejects invalid thinking_level on SendUserMessage, Steer, and SubmitInboxEvent.
	sVal := mustCreateSession(t, rt, store.Session{Title: "Validation", ActiveModel: "anthropic/claude-reason"})
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "bad-msg", SessionID: sVal.ID, Text: "hi", ThinkingLevel: model.ThinkingLevel("mega"),
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SendUserMessage(invalid thinking) err = %v, want ErrInvalidInput", err)
	}
	if _, err := rt.Steer(ctx, core.SteerRequest{
		IdempotencyKey: "bad-steer", SessionID: sVal.ID, Text: "hi", ThinkingLevel: model.ThinkingLevel("mega"),
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Steer(invalid thinking) err = %v, want ErrInvalidInput", err)
	}
	if _, _, err := rt.SubmitInboxEvent(ctx, core.SubmitEventRequest{
		IdempotencyKey: "bad-raw", SessionID: sVal.ID, Type: core.InboxEventTypeUserMessage,
		Payload: json.RawMessage(`{"text":"hi","thinking_level":"mega"}`),
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("SubmitInboxEvent(invalid thinking) err = %v, want ErrInvalidInput", err)
	}

	// 2. Fallback to model DefaultThinking (medium) + verify RunStepEventData and MessageEventData carry thinking_level.
	sDefault := mustCreateSession(t, rt, store.Session{Title: "Default", ActiveModel: "anthropic/claude-reason"})
	sub := mustSubscribeSession(t, rt, sDefault.ID)
	mustSendMsg(t, rt, sDefault.ID, "k-def", "default thinking")
	waitRuns(sDefault.ID, 1)

	var sawStepThinking, sawMsgThinking model.ThinkingLevel
	deadline := time.After(2 * time.Second)
	for sawStepThinking == "" || sawMsgThinking == "" {
		select {
		case ev := <-sub.Events():
			if ev.Type == core.EventRunStepStarted {
				var d core.RunStepEventData
				if err := json.Unmarshal(ev.Data, &d); err == nil {
					sawStepThinking = d.ThinkingLevel
				}
			}
			if ev.Type == core.EventMessageAppended {
				var d core.MessageEventData
				if err := json.Unmarshal(ev.Data, &d); err == nil && d.Role == model.RoleAssistant {
					sawMsgThinking = d.ThinkingLevel
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for thinking_level in SSE events (step=%q msg=%q)", sawStepThinking, sawMsgThinking)
		}
	}
	if sawStepThinking != model.ThinkingLevelMedium || sawMsgThinking != model.ThinkingLevelMedium {
		t.Fatalf("default thinking events = (step=%q, msg=%q), want medium", sawStepThinking, sawMsgThinking)
	}

	// 3. Session-level thinking_level overrides model default; per-message thinking_level overrides session and clamps xhigh -> high.
	sSess := mustCreateSession(t, rt, store.Session{
		Title: "SessionHigh", ActiveModel: "anthropic/claude-reason", ThinkingLevel: model.ThinkingLevelLow,
	})
	mustSendMsg(t, rt, sSess.ID, "k-sess-1", "use session low")
	waitRuns(sSess.ID, 1)

	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "k-sess-2", SessionID: sSess.ID, Text: "override xhigh -> clamp high",
		ThinkingLevel: model.ThinkingLevelXHigh,
	}); err != nil {
		t.Fatalf("SendUserMessage(xhigh): %v", err)
	}
	waitRuns(sSess.ID, 2)

	// 4. Coalesced batch picks the last non-empty thinking_level.
	sBatch := mustCreateSession(t, rt, store.Session{
		Title: "Batch", ActiveModel: "anthropic/claude-reason", Paused: true, ThinkingLevel: model.ThinkingLevelMedium,
	})
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "k-batch-1", SessionID: sBatch.ID, Text: "first high", ThinkingLevel: model.ThinkingLevelHigh,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "k-batch-2", SessionID: sBatch.ID, Text: "second low", ThinkingLevel: model.ThinkingLevelLow,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "k-batch-3", SessionID: sBatch.ID, Text: "third empty keeps low",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ResumeSession(ctx, sBatch.ID); err != nil {
		t.Fatal(err)
	}
	waitRuns(sBatch.ID, 1)

	// 5. Non-reasoning model degrades session/message thinking_level to off safely.
	sPlain := mustCreateSession(t, rt, store.Session{
		Title: "Plain", ActiveModel: "anthropic/claude-plain", ThinkingLevel: model.ThinkingLevelHigh,
	})
	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "k-plain", SessionID: sPlain.ID, Text: "plain model", ThinkingLevel: model.ThinkingLevelMax,
	}); err != nil {
		t.Fatal(err)
	}
	waitRuns(sPlain.ID, 1)

	// 6. Mid-run Steer updates thinking_level for subsequent steps in the same Run.
	sSteer := mustCreateSession(t, rt, store.Session{
		Title: "SteerThinking", ActiveModel: "anthropic/claude-reason", ThinkingLevel: model.ThinkingLevelHigh,
	})
	mu.Lock()
	holdStep = true
	mu.Unlock()
	mustSendMsg(t, rt, sSteer.ID, "k-steer-start", "start high")
	select {
	case <-step1Ch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for step 1")
	}
	steerRes, err := rt.Steer(ctx, core.SteerRequest{
		IdempotencyKey: "k-steer-off", SessionID: sSteer.ID, Text: "switch to off", ThinkingLevel: model.ThinkingLevelOff,
	})
	if err != nil || steerRes.Disposition != core.SteerMergedActiveRun {
		t.Fatalf("Steer() = (%+v, %v), want merged_active_run", steerRes, err)
	}
	mu.Lock()
	holdStep = false
	mu.Unlock()
	close(release1)
	waitRuns(sSteer.ID, 1)

	// Verify exact sequence of clamped ThinkingLevels received by the provider across all steps.
	want := []model.ThinkingLevel{
		model.ThinkingLevelMedium, // sDefault: model default
		model.ThinkingLevelLow,    // sSess run 1: session low
		model.ThinkingLevelHigh,   // sSess run 2: message xhigh clamped to high
		model.ThinkingLevelLow,    // sBatch: coalesced [high, low, ""] -> low
		model.ThinkingLevelOff,    // sPlain: non-reasoning -> off
		model.ThinkingLevelHigh,   // sSteer step 1: session high
		model.ThinkingLevelOff,    // sSteer step 2: steer switched to off
	}
	mu.Lock()
	got := append([]model.ThinkingLevel(nil), observed...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("provider observed %d calls %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("call[%d] thinking_level = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}
