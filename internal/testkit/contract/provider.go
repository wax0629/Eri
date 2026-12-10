package contract

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

const contractTimeout = 5 * time.Second

// ProviderScenario constructs a fresh Provider and GenerateRequest for one contract subtest.
type ProviderScenario func(t *testing.T) (model.Provider, *model.GenerateRequest)

// CancelStreamSetup configures a cancellable streaming scenario for contract verification.
type CancelStreamSetup struct {
	Provider       model.Provider
	Request        *model.GenerateRequest
	WaitFirstEvent bool
	WaitIdle       func(t *testing.T)
}

// ProviderCancelScenario constructs a slow or blocking stream setup reacting to ctx cancellation.
type ProviderCancelScenario func(t *testing.T) CancelStreamSetup

// ProviderContract defines the shared behavioral contract for all model.Provider implementations.
type ProviderContract struct {
	Name                string
	TextStream          ProviderScenario
	ExpectedText        string
	ToolUseStream       ProviderScenario
	PreFirstError       ProviderScenario
	ExpectPreFirstError func(t *testing.T, err error)
	CancelStream        ProviderCancelScenario
}

// CollectStream drains p.Stream until channel close or ctx expiration.
func CollectStream(ctx context.Context, p model.Provider, req *model.GenerateRequest) ([]model.StreamEvent, error) {
	ch, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	var events []model.StreamEvent
	for {
		select {
		case <-ctx.Done():
			return events, ctx.Err()
		case ev, ok := <-ch:
			if !ok {
				return events, nil
			}
			events = append(events, ev)
		}
	}
}

// RunProviderContract executes the shared Provider contract suite against c.
func RunProviderContract(t *testing.T, c ProviderContract) {
	t.Helper()
	if c.TextStream == nil || c.ToolUseStream == nil || c.PreFirstError == nil || c.CancelStream == nil {
		t.Fatal("ProviderContract scenarios must all be non-nil")
	}
	t.Run("text_stream", func(t *testing.T) { runTextOrToolContract(t, c.TextStream, c.ExpectedText, false) })
	t.Run("tool_use_stream", func(t *testing.T) { runTextOrToolContract(t, c.ToolUseStream, "", true) })
	t.Run("pre_first_error", func(t *testing.T) { runPreFirstErrorContract(t, c.PreFirstError, c.ExpectPreFirstError) })
	t.Run("cancel_stream", func(t *testing.T) { runCancelContract(t, c.CancelStream) })
}

func runTextOrToolContract(t *testing.T, setup ProviderScenario, wantText string, expectTools bool) {
	t.Helper()
	p, req := setup(t)
	if strings.TrimSpace(p.Name()) == "" {
		t.Fatal("Provider.Name() must be non-empty")
	}
	var orig []model.Message
	if req != nil {
		orig = model.CloneMessages(req.Messages)
	}
	ctx, cancel := context.WithTimeout(context.Background(), contractTimeout)
	defer cancel()

	events, err := CollectStream(ctx, p, req)
	if err != nil {
		t.Fatalf("CollectStream failed: %v", err)
	}
	if req != nil && !reflect.DeepEqual(req.Messages, orig) {
		t.Fatal("Provider.Stream mutated req.Messages")
	}

	var text strings.Builder
	started, ended, hasUsage := map[string]bool{}, map[string]bool{}, false
	for i, ev := range events {
		if !ev.Type.IsValid() || ev.Type == model.StreamEventError {
			t.Fatalf("event[%d] invalid or error: %+v", i, ev)
		}
		switch ev.Type {
		case model.StreamEventTextDelta:
			text.WriteString(ev.Delta)
		case model.StreamEventToolUseStart:
			if ev.ToolUseID == "" || ev.ToolName == "" {
				t.Fatalf("event[%d] tool_use_start missing id/name: %+v", i, ev)
			}
			started[ev.ToolUseID] = true
		case model.StreamEventToolUseDelta:
			if !started[ev.ToolUseID] {
				t.Fatalf("event[%d] tool_use_delta for unstarted tool %q", i, ev.ToolUseID)
			}
		case model.StreamEventToolUseEnd:
			if !started[ev.ToolUseID] || ev.ToolName == "" || !json.Valid(ev.ToolInput) {
				t.Fatalf("event[%d] invalid tool_use_end: %+v", i, ev)
			}
			ended[ev.ToolUseID] = true
		case model.StreamEventUsage:
			if !ev.Usage.IsValid() {
				t.Fatalf("event[%d] invalid Usage: %+v", i, ev.Usage)
			}
			hasUsage = true
		}
	}
	if !hasUsage {
		t.Fatal("stream must emit valid StreamEventUsage")
	}
	wantReason := model.StopReasonStop
	if expectTools {
		wantReason = model.StopReasonToolUse
		if len(started) == 0 || len(ended) != len(started) {
			t.Fatalf("ToolUseStream started=%d ended=%d, want matched tool calls", len(started), len(ended))
		}
	} else if text.Len() == 0 || (wantText != "" && text.String() != wantText) {
		t.Fatalf("TextStream text=%q (want %q)", text.String(), wantText)
	}
	if len(events) == 0 || events[len(events)-1].Type != model.StreamEventDone || events[len(events)-1].StopReason != wantReason {
		t.Fatalf("final event invalid, want done/%q (events=%+v)", wantReason, events)
	}
}

func runPreFirstErrorContract(t *testing.T, setup ProviderScenario, checkErr func(*testing.T, error)) {
	t.Helper()
	p, req := setup(t)
	var orig []model.Message
	if req != nil {
		orig = model.CloneMessages(req.Messages)
	}
	ctx, cancel := context.WithTimeout(context.Background(), contractTimeout)
	defer cancel()

	ch, err := p.Stream(ctx, req)
	if req != nil && !reflect.DeepEqual(req.Messages, orig) {
		t.Fatal("Provider.Stream mutated req.Messages")
	}
	if err != nil {
		if ch != nil {
			t.Fatal("Stream returned non-nil channel with non-nil error")
		}
		if checkErr != nil {
			checkErr(t, err)
		}
		return
	}
	count := 0
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("PreFirstError channel did not close: %v", ctx.Err())
		case ev, ok := <-ch:
			if !ok {
				if count == 0 {
					t.Fatal("PreFirstError closed with zero events")
				}
				return
			}
			if ev.Type != model.StreamEventError || strings.TrimSpace(ev.Error) == "" {
				t.Fatalf("PreFirstError emitted non-error event: %+v", ev)
			}
			count++
		}
	}
}

func runCancelContract(t *testing.T, setup ProviderCancelScenario) {
	t.Helper()
	for _, tc := range []struct {
		name           string
		alreadyCancel  bool
		drainAfterStop bool
	}{
		{name: "already_canceled", alreadyCancel: true, drainAfterStop: true},
		{name: "drain_after_cancel", drainAfterStop: true},
		{name: "abandon_after_cancel", drainAfterStop: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setup(t)
			ctx, cancel := context.WithTimeout(context.Background(), contractTimeout)
			defer cancel()
			if tc.alreadyCancel {
				cancel()
			}
			ch, err := cfg.Provider.Stream(ctx, cfg.Request)
			if tc.alreadyCancel {
				if err == nil {
					drainCtx, drainCancel := context.WithTimeout(context.Background(), contractTimeout)
					defer drainCancel()
					waitChannelClosed(drainCtx, t, ch)
				}
				return
			}
			if err != nil {
				t.Fatalf("CancelStream Stream failed: %v", err)
			}
			if cfg.WaitFirstEvent {
				select {
				case <-ctx.Done():
					t.Fatalf("timed out waiting for initial event: %v", ctx.Err())
				case _, ok := <-ch:
					if !ok {
						t.Fatal("CancelStream closed before initial event")
					}
				}
			}
			cancel()
			if tc.drainAfterStop {
				drainCtx, drainCancel := context.WithTimeout(context.Background(), contractTimeout)
				defer drainCancel()
				waitChannelClosed(drainCtx, t, ch)
			}
			if cfg.WaitIdle != nil {
				cfg.WaitIdle(t)
			}
		})
	}
}

func waitChannelClosed(ctx context.Context, t *testing.T, ch <-chan model.StreamEvent) {
	t.Helper()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("stream channel did not close after cancel: %v", ctx.Err())
		case _, ok := <-ch:
			if !ok {
				return
			}
		}
	}
}
