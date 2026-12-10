package model

import "time"

// WithRetryBackoffObserverForTest installs a test-only callback invoked right before backoff waits.
func WithRetryBackoffObserverForTest(fn func(attempt int, delay time.Duration)) RetryOption {
	return func(r *RetryProvider) {
		r.onBackoffStart = fn
	}
}

// ConfigureOpenAICompletionsForTest overrides internal limits and exit hooks on an OpenAICompletionsProvider in tests.
func ConfigureOpenAICompletionsForTest(p *OpenAICompletionsProvider, maxToolCalls, maxToolArgBytes int, onStreamExit func()) {
	if maxToolCalls > 0 {
		p.maxToolCalls = maxToolCalls
	}
	if maxToolArgBytes > 0 {
		p.maxToolArgBytes = maxToolArgBytes
	}
	if onStreamExit != nil {
		p.onStreamExit = onStreamExit
	}
}
