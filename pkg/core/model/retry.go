package model

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"time"
)

const (
	// DefaultMaxRetries is the default number of retry attempts after an initial pre-first-event failure.
	DefaultMaxRetries = 3
	// DefaultRetryBaseDelay is the initial exponential backoff base interval before jitter.
	DefaultRetryBaseDelay = 1 * time.Second
	// DefaultMaxRetryDelay caps backoff and Retry-After wait intervals per attempt.
	DefaultMaxRetryDelay = 60 * time.Second
	// DefaultRetryJitterFactor applies +/-25% jitter around exponential backoff intervals.
	DefaultRetryJitterFactor = 0.25
	jitterPrecision          = 1_000_000
)

// RetryOption configures a RetryProvider decorator.
type RetryOption func(*RetryProvider)

// WithMaxRetries sets the maximum number of retry attempts after an initial failure (0 disables retries).
func WithMaxRetries(n int) RetryOption { return func(r *RetryProvider) { r.maxRetries = max(0, n) } }

// WithRetryBaseDelay sets the initial exponential backoff delay for retry attempt 1.
func WithRetryBaseDelay(d time.Duration) RetryOption {
	return func(r *RetryProvider) {
		if d >= 0 {
			r.baseDelay = d
		}
	}
}

// WithMaxRetryDelay caps the maximum sleep duration between retry attempts.
func WithMaxRetryDelay(d time.Duration) RetryOption {
	return func(r *RetryProvider) {
		if d > 0 {
			r.maxDelay = d
		}
	}
}

// WithRetryJitterFactor sets the symmetric jitter fraction in [0, 1] applied to exponential backoff.
func WithRetryJitterFactor(f float64) RetryOption {
	return func(r *RetryProvider) { r.jitterFactor = min(1, max(0, f)) }
}

// RetryProvider wraps a Provider with pre-first-event exponential backoff retry.
// Once any non-error StreamEvent has been emitted downstream, mid-stream failures are never retried.
type RetryProvider struct {
	inner          Provider
	maxRetries     int
	baseDelay      time.Duration
	maxDelay       time.Duration
	jitterFactor   float64
	randFloat      func() float64
	onBackoffStart func(attempt int, delay time.Duration)
}

// NewRetryProvider constructs a RetryProvider wrapping inner with defaults (MaxRetries=3, Base=1s, Max=60s, Jitter=0.25).
func NewRetryProvider(inner Provider, opts ...RetryOption) *RetryProvider {
	rp := &RetryProvider{
		inner: inner, maxRetries: DefaultMaxRetries,
		baseDelay: DefaultRetryBaseDelay, maxDelay: DefaultMaxRetryDelay,
		jitterFactor: DefaultRetryJitterFactor, randFloat: cryptoRandFloat64,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(rp)
		}
	}
	return rp
}

// Name returns the wrapped provider's name.
func (r *RetryProvider) Name() string {
	if r == nil || r.inner == nil {
		return ""
	}
	return r.inner.Name()
}

// Stream invokes the underlying Provider, retrying transient failures only before the first event
// reaches the caller. Canceling ctx during backoff immediately aborts and returns ctx.Err().
func (r *RetryProvider) Stream(ctx context.Context, req *GenerateRequest) (<-chan StreamEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, classifyTransportError(r.Name(), wireAPIFromRequest(req), "stream canceled", err)
	}
	if r == nil || r.inner == nil {
		return nil, &ProviderError{Kind: ProviderErrorInvalidInput, Message: "retry provider inner provider is nil"}
	}
	reqSnapshot := req.Clone()
	inCh, cancelAttempt, attempt, err := r.openWithRetry(ctx, reqSnapshot, 0)
	if err != nil {
		return nil, err
	}
	outCh := make(chan StreamEvent, 16)
	go r.forwardWithPreFirstRetry(ctx, reqSnapshot, outCh, inCh, cancelAttempt, attempt)
	return outCh, nil
}

func (r *RetryProvider) openWithRetry(
	ctx context.Context, req *GenerateRequest, startAttempt int,
) (<-chan StreamEvent, context.CancelFunc, int, error) {
	for attempt := startAttempt; ; attempt++ {
		attemptCtx, attemptCancel := context.WithCancel(withWireAttempt(ctx, attempt+1))
		inCh, err := r.inner.Stream(attemptCtx, req.Clone())
		if err == nil {
			return inCh, attemptCancel, attempt, nil
		}
		attemptCancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return nil, nil, attempt, err
			}
			return nil, nil, attempt, classifyTransportError(r.Name(), wireAPIFromRequest(req), "stream canceled", ctxErr)
		}
		if !IsRetryableError(err) || attempt >= r.maxRetries {
			return nil, nil, attempt, err
		}
		if waitErr := r.sleepBackoff(ctx, attempt, err); waitErr != nil {
			return nil, nil, attempt, waitErr
		}
	}
}

func (r *RetryProvider) forwardWithPreFirstRetry(
	ctx context.Context, req *GenerateRequest, outCh chan<- StreamEvent, inCh <-chan StreamEvent,
	cancelAttempt context.CancelFunc, attempt int,
) {
	defer close(outCh)
	defer func() {
		if cancelAttempt != nil {
			cancelAttempt()
		}
	}()
	emittedFirst := false
	for {
		var ev StreamEvent
		var ok bool
		select {
		case <-ctx.Done():
			return
		case ev, ok = <-inCh:
		}
		if !ok {
			if emittedFirst {
				return
			}
			retryErr := &ProviderError{Kind: ProviderErrorNetwork, Provider: r.Name(), WireAPI: wireAPIFromRequest(req), Retryable: true, Message: "stream closed before first event"}
			if attempt >= r.maxRetries {
				emitTerminalError(ctx, outCh, retryErr)
				return
			}
			if cancelAttempt != nil {
				cancelAttempt()
				cancelAttempt = nil
			}
			var okRetry bool
			if inCh, cancelAttempt, attempt, okRetry = r.retryOpen(ctx, req, outCh, attempt, retryErr); !okRetry {
				return
			}
			continue
		}
		if !emittedFirst && ev.Type == StreamEventError && ev.Err != nil && IsRetryableError(ev.Err) && attempt < r.maxRetries {
			if cancelAttempt != nil {
				cancelAttempt()
				cancelAttempt = nil
			}
			var okRetry bool
			if inCh, cancelAttempt, attempt, okRetry = r.retryOpen(ctx, req, outCh, attempt, ev.Err); !okRetry {
				return
			}
			continue
		}
		emittedFirst = true
		select {
		case outCh <- ev:
		case <-ctx.Done():
			return
		}
	}
}

func (r *RetryProvider) retryOpen(
	ctx context.Context, req *GenerateRequest, outCh chan<- StreamEvent, attempt int, retryErr error,
) (<-chan StreamEvent, context.CancelFunc, int, bool) {
	if r.sleepBackoff(ctx, attempt, retryErr) != nil {
		return nil, nil, attempt, false
	}
	nextCh, nextCancel, nextAttempt, err := r.openWithRetry(ctx, req, attempt+1)
	if err != nil {
		if ctx.Err() == nil {
			emitTerminalError(ctx, outCh, err)
		}
		return nil, nil, nextAttempt, false
	}
	return nextCh, nextCancel, nextAttempt, true
}

func emitTerminalError(ctx context.Context, outCh chan<- StreamEvent, err error) {
	select {
	case outCh <- StreamEvent{Type: StreamEventError, Error: err.Error(), Err: err}:
	case <-ctx.Done():
	}
}

func (r *RetryProvider) sleepBackoff(ctx context.Context, attempt int, err error) error {
	delay := r.computeDelay(attempt, err)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	if r.onBackoffStart != nil {
		r.onBackoffStart(attempt, delay)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *RetryProvider) computeDelay(attempt int, err error) time.Duration {
	var pe *ProviderError
	if errors.As(err, &pe) && pe.RetryAfter > 0 {
		if r.maxDelay > 0 {
			return min(pe.RetryAfter, r.maxDelay)
		}
		return pe.RetryAfter
	}
	delay := r.baseDelay
	if delay <= 0 {
		return 0
	}
	for range attempt {
		if r.maxDelay > 0 && delay >= r.maxDelay/2 {
			delay = r.maxDelay
			break
		}
		delay *= 2
	}
	if r.maxDelay > 0 {
		delay = min(delay, r.maxDelay)
	}
	if r.jitterFactor > 0 && r.randFloat != nil {
		mult := (1 - r.jitterFactor) + (2 * r.jitterFactor * r.randFloat())
		jittered := max(0, time.Duration(float64(delay)*mult))
		if r.maxDelay > 0 {
			jittered = min(jittered, r.maxDelay)
		}
		delay = jittered
	}
	return delay
}

func wireAPIFromRequest(req *GenerateRequest) WireAPI {
	if req == nil {
		return ""
	}
	return req.Model.WireAPI
}

func cryptoRandFloat64() float64 {
	n, err := rand.Int(rand.Reader, big.NewInt(jitterPrecision))
	if err != nil {
		return 0.5
	}
	return float64(n.Int64()) / float64(jitterPrecision)
}
