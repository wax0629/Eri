//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

type thinkingCaptureProvider struct {
	mu       sync.Mutex
	observed []model.ThinkingLevel
}

func (p *thinkingCaptureProvider) Name() string { return "thinking-e2e" }

func (p *thinkingCaptureProvider) Stream(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	p.mu.Lock()
	p.observed = append(p.observed, req.ThinkingLevel)
	p.mu.Unlock()

	ch := make(chan model.StreamEvent, 3)
	ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "thinking=" + string(req.ThinkingLevel)}
	ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
	close(ch)
	return ch, nil
}

func (p *thinkingCaptureProvider) Observed() []model.ThinkingLevel {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]model.ThinkingLevel(nil), p.observed...)
}

func TestThinkingLevelEndToEnd(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	prov := &thinkingCaptureProvider{}
	rt, err := core.New(
		core.WithHome(home),
		core.WithDefaultModel("openai/gpt-5"),
		core.WithProvider("*", prov),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close: %v", err)
		}
	})

	reasoningTrue := true
	reasoningFalse := false
	gpt5 := testkit.ModelCfg("gpt-5")
	gpt5.Reasoning = &reasoningTrue
	gpt5.DefaultThinking = model.ThinkingLevelMedium
	gpt5.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelOff:    "none",
		model.ThinkingLevelLow:    "low",
		model.ThinkingLevelMedium: "medium",
		model.ThinkingLevelHigh:   "high",
	})
	plain := testkit.ModelCfg("gpt-4o-mini")
	plain.Reasoning = &reasoningFalse
	plain.DefaultThinking = model.ThinkingLevelOff
	if err := rt.Models().UpsertProvider("openai", testkit.ProviderCfg(
		"OpenAI", model.WireAPIOpenAIResponses, "https://api.openai.com/v1", gpt5, plain,
	)); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}

	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("rt.Start: %v", err)
	}
	srv, err := server.New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	api := newE2EAPIClient(ts.URL)

	// 1. Create session with initial thinking_level=high.
	createRaw, createHdr := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{
		"title":          "Thinking E2E",
		"active_model":   "openai/gpt-5",
		"thinking_level": "high",
	}, http.StatusCreated)
	var created struct {
		ID            string              `json:"id"`
		Version       int64               `json:"version"`
		ThinkingLevel model.ThinkingLevel `json:"thinking_level"`
	}
	if err := json.Unmarshal(createRaw, &created); err != nil {
		t.Fatal(err)
	}
	if created.ThinkingLevel != model.ThinkingLevelHigh {
		t.Fatalf("created thinking_level = %q, want high", created.ThinkingLevel)
	}
	cursor := parseSnapshotCursor(t, createHdr)

	// 2. Open SSE stream from snapshot cursor for this session.
	sse, _ := openE2ESSE(t, ts.URL, url.Values{
		"after_seq":   {strconv.FormatUint(cursor.Seq, 10)},
		"instance_id": {cursor.InstanceID},
		"session_id":  {created.ID},
	}, "")
	defer sse.Close()

	// 3. Turn 1: send message without override -> uses session high.
	api.doJSON(t, http.MethodPost, "/api/sessions/"+created.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-think-1",
		"text":            "turn 1",
	}, http.StatusAccepted)
	waitSSEThinkingTurn(t, sse, model.ThinkingLevelHigh)

	// 4. PATCH session thinking_level to "" (model default medium) and verify session.updated SSE.
	api.doJSON(t, http.MethodPatch, "/api/sessions/"+created.ID, map[string]any{
		"version":        created.Version,
		"thinking_level": "",
	}, http.StatusOK)

	// 5. Turn 2: send message without override -> falls back to model default medium.
	api.doJSON(t, http.MethodPost, "/api/sessions/"+created.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-think-2",
		"text":            "turn 2",
	}, http.StatusAccepted)
	waitSSEThinkingTurn(t, sse, model.ThinkingLevelMedium)

	// 6. Turn 3: per-turn override ultra -> clamped to high (model ceiling).
	api.doJSON(t, http.MethodPost, "/api/sessions/"+created.ID+"/messages", map[string]any{
		"idempotency_key": "e2e-think-3",
		"text":            "turn 3",
		"thinking_level":  "ultra",
	}, http.StatusAccepted)
	waitSSEThinkingTurn(t, sse, model.ThinkingLevelHigh)

	// 7. Verify persisted assistant messages carry clamped thinking_level.
	msgRaw, _ := api.doJSON(t, http.MethodGet, "/api/sessions/"+created.ID+"/messages?limit=20", nil, http.StatusOK)
	var msgPage struct {
		Items []struct {
			Role          model.Role          `json:"role"`
			ThinkingLevel model.ThinkingLevel `json:"thinking_level"`
		} `json:"items"`
	}
	if err := json.Unmarshal(msgRaw, &msgPage); err != nil {
		t.Fatal(err)
	}
	var assistantLevels []model.ThinkingLevel
	for _, m := range msgPage.Items {
		if m.Role == model.RoleAssistant {
			assistantLevels = append(assistantLevels, m.ThinkingLevel)
		}
	}
	want := []model.ThinkingLevel{model.ThinkingLevelHigh, model.ThinkingLevelMedium, model.ThinkingLevelHigh}
	if len(assistantLevels) != len(want) {
		t.Fatalf("persisted assistant thinking_levels = %v, want %v", assistantLevels, want)
	}
	for i := range want {
		if assistantLevels[i] != want[i] {
			t.Fatalf("assistant[%d].thinking_level = %q, want %q", i, assistantLevels[i], want[i])
		}
	}
	gotObs := prov.Observed()
	if len(gotObs) != len(want) {
		t.Fatalf("provider observed = %v, want %v", gotObs, want)
	}
	for i := range want {
		if gotObs[i] != want[i] {
			t.Fatalf("provider[%d] = %q, want %q", i, gotObs[i], want[i])
		}
	}
}

func waitSSEThinkingTurn(t *testing.T, sse *e2eSSEStream, want model.ThinkingLevel) {
	t.Helper()
	var sawStep, sawMsg bool
	deadline := time.Now().Add(slice1WaitTimeout)
	for {
		frame, ok := sse.nextFrame(t, time.Until(deadline))
		if !ok {
			t.Fatalf("SSE stream closed unexpectedly before run.finished")
		}
		var ev core.Event
		if err := json.Unmarshal([]byte(frame.Data), &ev); err != nil {
			t.Fatalf("unmarshal SSE event (%q): %v", frame.Data, err)
		}
		switch ev.Type {
		case core.EventRunStepStarted:
			var d core.RunStepEventData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatalf("unmarshal run.step.started: %v", err)
			}
			if d.ThinkingLevel != want {
				t.Fatalf("run.step.started thinking_level = %q, want %q", d.ThinkingLevel, want)
			}
			sawStep = true
		case core.EventMessageAppended:
			var d core.MessageEventData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatalf("unmarshal message.appended: %v", err)
			}
			if d.Role == model.RoleAssistant {
				if d.ThinkingLevel != want {
					t.Fatalf("message.appended thinking_level = %q, want %q", d.ThinkingLevel, want)
				}
				sawMsg = true
			}
		case core.EventRunFinished:
			if !sawStep || !sawMsg {
				t.Fatalf("run.finished before seeing step=%v msg=%v thinking_level", sawStep, sawMsg)
			}
			return
		}
	}
}
