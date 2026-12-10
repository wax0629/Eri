package model_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

type scriptAttempt struct {
	err           error
	events        []model.StreamEvent
	beforeEvents  <-chan struct{}
	holdUntilDone bool
	onCanceled    chan struct{}
}

type scriptProvider struct {
	name     string
	attempts atomic.Int32
	fn       func(attempt int, req *model.GenerateRequest) scriptAttempt
}

func (p *scriptProvider) Name() string { return p.name }

func (p *scriptProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	step := p.fn(int(p.attempts.Add(1)), req)
	if step.err != nil {
		return nil, step.err
	}
	ch := make(chan model.StreamEvent, len(step.events))
	go func() {
		defer close(ch)
		if step.beforeEvents != nil {
			select {
			case <-step.beforeEvents:
			case <-ctx.Done():
				if step.onCanceled != nil {
					close(step.onCanceled)
				}
				return
			}
		}
		for _, ev := range step.events {
			select {
			case <-ctx.Done():
				if step.onCanceled != nil {
					close(step.onCanceled)
				}
				return
			case ch <- ev:
			}
		}
		if step.holdUntilDone {
			<-ctx.Done()
			if step.onCanceled != nil {
				close(step.onCanceled)
			}
		}
	}()
	return ch, nil
}

func TestRetryProviderBehaviorAndInvariants(t *testing.T) {
	t.Parallel()

	req := &model.GenerateRequest{
		Model:    testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-5"),
		Messages: []model.Message{testkit.UserText("ping")},
	}

	t.Run("retries_429_and_503_before_first_event", func(t *testing.T) {
		t.Parallel()
		base := &scriptProvider{
			name: "openai",
			fn: func(attempt int, _ *model.GenerateRequest) scriptAttempt {
				switch attempt {
				case 1:
					return scriptAttempt{err: &model.ProviderError{Kind: model.ProviderErrorRateLimited, StatusCode: 429, RetryAfter: 5 * time.Millisecond, Retryable: true}}
				case 2:
					return scriptAttempt{err: &model.ProviderError{Kind: model.ProviderErrorUpstream, StatusCode: 503, Retryable: true}}
				default:
					return scriptAttempt{events: []model.StreamEvent{
						{Type: model.StreamEventTextDelta, Delta: "ok"},
						{Type: model.StreamEventUsage, Usage: testkit.UsageNoCache(5, 1, 0)},
						{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
					}}
				}
			},
		}
		rp := model.NewRetryProvider(base, model.WithMaxRetries(3), model.WithRetryBaseDelay(2*time.Millisecond),
			model.WithMaxRetryDelay(10*time.Millisecond), model.WithRetryJitterFactor(0.1))
		if rp.Name() != "openai" {
			t.Fatalf("Name = %q", rp.Name())
		}
		events, err := contract.CollectStream(context.Background(), rp, req)
		if err != nil || base.attempts.Load() != 3 || len(events) != 3 || events[0].Delta != "ok" {
			t.Fatalf("err=%v attempts=%d events=%+v", err, base.attempts.Load(), events)
		}
	})

	t.Run("non_retryable_and_exhausted_fail_cleanly", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			err      error
			maxRetry int
			wantAtt  int32
			wantSent error
		}{
			{"400_immediate", &model.ProviderError{Kind: model.ProviderErrorBadRequest, StatusCode: 400}, 3, 1, model.ErrProviderBadRequest},
			{"401_immediate", &model.ProviderError{Kind: model.ProviderErrorAuth, StatusCode: 401}, 3, 1, model.ErrProviderAuth},
			{"500_exhausted", &model.ProviderError{Kind: model.ProviderErrorUpstream, StatusCode: 500, Retryable: true}, 2, 3, model.ErrProviderUpstream},
		} {
			base := &scriptProvider{name: "openai", fn: func(int, *model.GenerateRequest) scriptAttempt { return scriptAttempt{err: tc.err} }}
			rp := model.NewRetryProvider(base, model.WithMaxRetries(tc.maxRetry), model.WithRetryBaseDelay(time.Millisecond))
			_, err := rp.Stream(context.Background(), req)
			if !errors.Is(err, tc.wantSent) || base.attempts.Load() != tc.wantAtt {
				t.Fatalf("%s: err=%v attempts=%d, want %d", tc.name, err, base.attempts.Load(), tc.wantAtt)
			}
		}
		if _, err := model.NewRetryProvider(nil).Stream(context.Background(), req); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Fatalf("nil inner err=%v", err)
		}
	})

	t.Run("never_retries_after_first_event_emitted", func(t *testing.T) {
		t.Parallel()
		base := &scriptProvider{
			name: "openai",
			fn: func(int, *model.GenerateRequest) scriptAttempt {
				return scriptAttempt{events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "first-token"},
					{Type: model.StreamEventError, Error: model.ErrStreamIdleTimeout.Error(), Err: model.ErrStreamIdleTimeout},
				}}
			},
		}
		rp := model.NewRetryProvider(base, model.WithMaxRetries(3), model.WithRetryBaseDelay(time.Millisecond))
		events, err := contract.CollectStream(context.Background(), rp, req)
		if err != nil || base.attempts.Load() != 1 || len(events) != 2 || events[1].Type != model.StreamEventError {
			t.Fatalf("mid-stream err=%v attempts=%d events=%+v", err, base.attempts.Load(), events)
		}
	})

	t.Run("pre_first_channel_retry_matrix", func(t *testing.T) {
		t.Parallel()
		pe302 := model.ClassifyHTTPStatusError("anthropic", model.WireAPIAnthropicMessages, 302, nil, nil)
		for _, tc := range []struct {
			name     string
			maxRetry int
			fn       func(int, *model.GenerateRequest) scriptAttempt
			wantAtt  int32
			wantType model.StreamEventType
		}{
			{
				name: "recovers_after_structured_transient_error_and_eof", maxRetry: 3, wantAtt: 3, wantType: model.StreamEventTextDelta,
				fn: func(attempt int, _ *model.GenerateRequest) scriptAttempt {
					switch attempt {
					case 1:
						pe := &model.ProviderError{Kind: model.ProviderErrorRateLimited, StatusCode: 429, Retryable: true, Message: "limit"}
						return scriptAttempt{events: []model.StreamEvent{{Type: model.StreamEventError, Error: pe.Error(), Err: pe}}}
					case 2:
						return scriptAttempt{}
					default:
						return scriptAttempt{events: []model.StreamEvent{{Type: model.StreamEventTextDelta, Delta: "ok"}, {Type: model.StreamEventDone, StopReason: model.StopReasonStop}}}
					}
				},
			},
			{
				name: "non_retryable_302_upstream_event_no_retry", maxRetry: 3, wantAtt: 1, wantType: model.StreamEventError,
				fn: func(int, *model.GenerateRequest) scriptAttempt {
					return scriptAttempt{events: []model.StreamEvent{{Type: model.StreamEventError, Error: pe302.Error(), Err: pe302}}}
				},
			},
			{
				name: "unstructured_error_text_no_retry", maxRetry: 3, wantAtt: 1, wantType: model.StreamEventError,
				fn: func(int, *model.GenerateRequest) scriptAttempt {
					return scriptAttempt{events: []model.StreamEvent{{Type: model.StreamEventError, Error: "provider error (rate_limited): text only"}}}
				},
			},
			{
				name: "zero_retries_pre_first_eof_emits_error", maxRetry: 0, wantAtt: 1, wantType: model.StreamEventError,
				fn: func(int, *model.GenerateRequest) scriptAttempt { return scriptAttempt{} },
			},
			{
				name: "eof_exhausted_emits_error", maxRetry: 1, wantAtt: 2, wantType: model.StreamEventError,
				fn: func(int, *model.GenerateRequest) scriptAttempt { return scriptAttempt{} },
			},
			{
				name: "eof_then_401_emits_error", maxRetry: 2, wantAtt: 2, wantType: model.StreamEventError,
				fn: func(attempt int, _ *model.GenerateRequest) scriptAttempt {
					if attempt == 1 {
						return scriptAttempt{}
					}
					return scriptAttempt{err: &model.ProviderError{Kind: model.ProviderErrorAuth, StatusCode: 401}}
				},
			},
		} {
			base := &scriptProvider{name: "anthropic", fn: tc.fn}
			rp := model.NewRetryProvider(base, model.WithMaxRetries(tc.maxRetry), model.WithRetryBaseDelay(time.Millisecond))
			events, err := contract.CollectStream(context.Background(), rp, req)
			if err != nil || base.attempts.Load() != tc.wantAtt || len(events) == 0 || events[0].Type != tc.wantType {
				t.Fatalf("%s: err=%v attempts=%d events=%+v", tc.name, err, base.attempts.Load(), events)
			}
		}
	})

	t.Run("cancels_replaced_attempt_and_snapshots_request", func(t *testing.T) {
		t.Parallel()
		attempt1Canceled := make(chan struct{})
		releaseAttempt1Err := make(chan struct{})
		var attempt2Trace string
		base := &scriptProvider{
			name: "openai",
			fn: func(attempt int, r *model.GenerateRequest) scriptAttempt {
				if attempt == 1 {
					pe := &model.ProviderError{Kind: model.ProviderErrorUpstream, StatusCode: 503, Retryable: true, Message: "retry"}
					return scriptAttempt{
						beforeEvents:  releaseAttempt1Err,
						events:        []model.StreamEvent{{Type: model.StreamEventError, Error: pe.Error(), Err: pe}},
						holdUntilDone: true,
						onCanceled:    attempt1Canceled,
					}
				}
				select {
				case <-attempt1Canceled:
				case <-time.After(time.Second):
					t.Error("replaced attempt 1 was not canceled before attempt 2 started")
				}
				attempt2Trace = r.Metadata["trace"]
				return scriptAttempt{events: []model.StreamEvent{
					{Type: model.StreamEventTextDelta, Delta: "recovered"},
					{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				}}
			},
		}
		mutReq := req.Clone()
		mutReq.Metadata = map[string]string{"trace": "initial"}
		rp := model.NewRetryProvider(base, model.WithMaxRetries(2), model.WithRetryBaseDelay(time.Millisecond))

		ch, err := rp.Stream(context.Background(), mutReq)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		mutReq.Metadata["trace"] = "mutated-after-stream"
		close(releaseAttempt1Err)

		var got []model.StreamEvent
		for ev := range ch {
			got = append(got, ev)
		}
		if len(got) != 2 || got[0].Delta != "recovered" || attempt2Trace != "initial" {
			t.Fatalf("got=%+v attempt2Trace=%q", got, attempt2Trace)
		}
	})

	t.Run("ctx_cancel_during_backoff_exits_immediately", func(t *testing.T) {
		t.Parallel()
		backoffStarted := make(chan struct{}, 1)
		base := &scriptProvider{
			name: "openai",
			fn: func(int, *model.GenerateRequest) scriptAttempt {
				return scriptAttempt{err: &model.ProviderError{Kind: model.ProviderErrorRateLimited, StatusCode: 429, RetryAfter: 30 * time.Second, Retryable: true}}
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rp := model.NewRetryProvider(base,
			model.WithMaxRetries(3),
			model.WithMaxRetryDelay(60*time.Second),
			model.WithRetryBackoffObserverForTest(func(int, time.Duration) {
				select {
				case backoffStarted <- struct{}{}:
				default:
				}
				cancel()
			}),
		)
		start := time.Now()
		_, err := rp.Stream(ctx, req)
		if !errors.Is(err, context.Canceled) || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("cancel took %v err=%v", time.Since(start), err)
		}
		select {
		case <-backoffStarted:
		default:
			t.Fatal("cancel did not happen during backoff wait")
		}
	})
}
