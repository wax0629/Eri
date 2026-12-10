package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxProviderErrorTextBytes = 256
	maxParsedRetryAfter       = 24 * time.Hour
)

// ProviderErrorKind categorizes failures returned by streaming LLM providers.
type ProviderErrorKind string

// Supported ProviderErrorKind categories returned by provider helpers and adapters.
const (
	ProviderErrorInvalidInput ProviderErrorKind = "invalid_input"
	ProviderErrorAuth         ProviderErrorKind = "auth"
	ProviderErrorBadRequest   ProviderErrorKind = "bad_request"
	ProviderErrorRateLimited  ProviderErrorKind = "rate_limited"
	ProviderErrorUpstream     ProviderErrorKind = "upstream"
	ProviderErrorTimeout      ProviderErrorKind = "timeout"
	ProviderErrorNetwork      ProviderErrorKind = "network"
	ProviderErrorCanceled     ProviderErrorKind = "canceled"
	ProviderErrorStream       ProviderErrorKind = "stream"
)

// Sentinel errors matched by ProviderError.Is for errors.Is checks.
var (
	ErrProviderInvalidInput = errors.New("provider invalid input")
	ErrProviderAuth         = errors.New("provider authentication failed")
	ErrProviderBadRequest   = errors.New("provider bad request")
	ErrProviderRateLimited  = errors.New("provider rate limited")
	ErrProviderUpstream     = errors.New("provider upstream error")
	ErrProviderTimeout      = errors.New("provider timeout")
	ErrProviderNetwork      = errors.New("provider network error")
	ErrProviderCanceled     = errors.New("provider request canceled")
	ErrProviderStream       = errors.New("provider stream error")
	ErrStreamIdleTimeout    = errors.New("stream idle read timeout")
)

var providerErrorSentinels = map[ProviderErrorKind]error{
	ProviderErrorInvalidInput: ErrProviderInvalidInput, ProviderErrorAuth: ErrProviderAuth,
	ProviderErrorBadRequest: ErrProviderBadRequest, ProviderErrorRateLimited: ErrProviderRateLimited,
	ProviderErrorUpstream: ErrProviderUpstream, ProviderErrorTimeout: ErrProviderTimeout,
	ProviderErrorNetwork: ErrProviderNetwork, ProviderErrorCanceled: ErrProviderCanceled,
	ProviderErrorStream: ErrProviderStream,
}

// IsValid reports whether k is a supported ProviderErrorKind.
func (k ProviderErrorKind) IsValid() bool { _, ok := providerErrorSentinels[k]; return ok }

// ProviderError describes a categorized failure during request setup, HTTP transport, or SSE reading,
// without exposing credential headers or URL secrets.
type ProviderError struct {
	Kind              ProviderErrorKind
	Provider, Message string
	WireAPI           WireAPI
	StatusCode        int
	RetryAfter        time.Duration
	Retryable         bool
	Err               error
}

// Error returns a concise diagnostic summary free of credentials and raw query secrets.
func (e *ProviderError) Error() string {
	head := fmt.Sprintf("provider error (%s)", e.Kind)
	if e.Provider != "" {
		head = fmt.Sprintf("provider %s (%s)", e.Provider, e.Kind)
	}
	parts := []string{head}
	if e.StatusCode > 0 {
		parts = append(parts, fmt.Sprintf("status=%d", e.StatusCode))
	}
	if e.RetryAfter > 0 {
		parts = append(parts, fmt.Sprintf("retry_after=%s", e.RetryAfter))
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	return strings.Join(parts, ": ")
}

// Unwrap returns the underlying wrapped error, if any.
func (e *ProviderError) Unwrap() error { return e.Err }

// Is supports errors.Is matching against ErrProvider* sentinel errors.
func (e *ProviderError) Is(target error) bool { return providerErrorSentinels[e.Kind] == target }

// IsRetryableError reports whether err is a transient failure safe to retry before the first event.
func IsRetryableError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.Retryable
	}
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStreamIdleTimeout) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || (errors.As(err, &ne) && ne.Timeout())
}

// ParseRetryAfter parses an HTTP Retry-After (seconds or HTTP-date) or Retry-After-Ms header.
func ParseRetryAfter(header http.Header, now time.Time) time.Duration {
	clampSecs := func(s float64) time.Duration {
		if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0 {
			return 0
		}
		return min(time.Duration(min(s, maxParsedRetryAfter.Seconds())*float64(time.Second)), maxParsedRetryAfter)
	}
	if raw := strings.TrimSpace(header.Get("Retry-After")); raw != "" {
		if secs, err := strconv.ParseFloat(raw, 64); err == nil {
			return clampSecs(secs)
		}
		if t, err := http.ParseTime(raw); err == nil && t.After(now) {
			return min(t.Sub(now), maxParsedRetryAfter)
		}
		return 0
	}
	if ms, err := strconv.ParseFloat(strings.TrimSpace(header.Get("Retry-After-Ms")), 64); err == nil {
		return clampSecs(ms / 1000.0)
	}
	return 0
}

// ClassifyHTTPStatusError maps a non-2xx HTTP response into a categorized ProviderError.
func ClassifyHTTPStatusError(provider string, wireAPI WireAPI, statusCode int, header http.Header, body []byte) *ProviderError {
	pe := &ProviderError{Provider: provider, WireAPI: wireAPI, StatusCode: statusCode, Message: summarizeProviderErrorBody(statusCode, body)}
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		pe.Kind = ProviderErrorAuth
	case statusCode == http.StatusTooManyRequests:
		pe.Kind, pe.Retryable, pe.RetryAfter = ProviderErrorRateLimited, true, ParseRetryAfter(header, time.Now())
	case statusCode == http.StatusRequestTimeout:
		pe.Kind, pe.Retryable = ProviderErrorTimeout, true
	case statusCode >= 400 && statusCode < 500:
		pe.Kind = ProviderErrorBadRequest
	case statusCode >= 500 && statusCode < 600:
		pe.Kind, pe.Retryable, pe.RetryAfter = ProviderErrorUpstream, true, ParseRetryAfter(header, time.Now())
	default:
		pe.Kind = ProviderErrorUpstream
	}
	return pe
}

func classifyTransportError(provider string, wireAPI WireAPI, msg string, err error) *ProviderError {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cp := *urlErr
		if u, parseErr := url.Parse(urlErr.URL); parseErr == nil {
			u.User, u.RawQuery, u.Fragment = nil, "", ""
			cp.URL = u.String()
		} else {
			cp.URL = "<redacted-url>"
		}
		err = &cp
	}
	pe := &ProviderError{Provider: provider, WireAPI: wireAPI, Message: msg, Err: err}
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		pe.Kind = ProviderErrorCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrStreamIdleTimeout), errors.As(err, &ne) && ne.Timeout():
		pe.Kind, pe.Retryable = ProviderErrorTimeout, true
	default:
		pe.Kind, pe.Retryable = ProviderErrorNetwork, true
	}
	return pe
}

func summarizeProviderErrorBody(statusCode int, body []byte) string {
	raw := extractErrorMessage(body)
	if raw == "" {
		trimmed := bytes.TrimSpace(body)
		lower := bytes.ToLower(trimmed[:min(len(trimmed), 32)])
		if len(trimmed) > 0 && !bytes.HasPrefix(lower, []byte("<!doctype")) && !bytes.HasPrefix(lower, []byte("<html")) {
			raw = string(trimmed)
		}
	}
	cleaned := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw))
	for len(cleaned) > maxProviderErrorTextBytes {
		runes := []rune(cleaned)
		cleaned = strings.TrimSpace(string(runes[:len(runes)-1]))
	}
	if cleaned != "" {
		return cleaned
	}
	return http.StatusText(statusCode)
}
