package model

import "time"

// WithRetryBackoffObserverForTest installs a test-only callback invoked right before backoff waits.
func WithRetryBackoffObserverForTest(fn func(attempt int, delay time.Duration)) RetryOption {
	return func(r *RetryProvider) {
		r.onBackoffStart = fn
	}
}
