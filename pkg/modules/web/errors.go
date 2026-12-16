package web

import (
	"errors"
	"fmt"
)

var (
	// ErrInvalidConfig indicates invalid client configuration or a nil client passed to ModuleOption.
	ErrInvalidConfig = errors.New("invalid web configuration")
	// ErrInvalidURL indicates a missing, malformed, or non-http(s) URL (including redirect targets).
	ErrInvalidURL = errors.New("invalid web URL")
	// ErrBlockedHost indicates a request targeted a loopback, private, link-local, or otherwise blocked host.
	ErrBlockedHost = errors.New("blocked web host")
	// ErrTooManyRedirects indicates a request exceeded the configured redirect limit or hit a redirect loop.
	ErrTooManyRedirects = errors.New("too many redirects")
	// ErrTimeout indicates a web fetch or search request timed out.
	ErrTimeout = errors.New("web request timed out")
	// ErrUnreachable indicates a host could not be reached due to DNS, dial, TLS, or transport failure.
	ErrUnreachable = errors.New("web host unreachable")
	// ErrHTTPStatus indicates the upstream server returned a non-2xx HTTP status code.
	ErrHTTPStatus = errors.New("unexpected HTTP status")
	// ErrUnsupportedContentType indicates the response MIME type or payload is binary or unsupported for text extraction.
	ErrUnsupportedContentType = errors.New("unsupported content type")
	// ErrBodyTooLarge indicates the response body exceeded the configured hard byte limit.
	ErrBodyTooLarge = errors.New("response body too large")
	// ErrSearchUnavailable indicates no usable search provider is configured or enabled.
	ErrSearchUnavailable = errors.New("web search unavailable")
)

// HTTPStatusError wraps ErrHTTPStatus with the upstream HTTP status code, status text, and target URL.
type HTTPStatusError struct {
	StatusCode int
	Status     string
	URL        string
}

// Error implements the error interface.
func (e *HTTPStatusError) Error() string {
	status := e.Status
	if status == "" && e.StatusCode > 0 {
		status = fmt.Sprintf("%d", e.StatusCode)
	}
	if e.URL != "" {
		return fmt.Sprintf("%s: HTTP %s for %s", ErrHTTPStatus, status, e.URL)
	}
	if status != "" {
		return fmt.Sprintf("%s: HTTP %s", ErrHTTPStatus, status)
	}
	return ErrHTTPStatus.Error()
}

// Unwrap allows errors.Is(err, ErrHTTPStatus) to match HTTPStatusError.
func (e *HTTPStatusError) Unwrap() error { return ErrHTTPStatus }
