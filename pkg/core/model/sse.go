package model

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxSSELineBytes caps a single SSE line at 16 MiB to support large payloads while bounding memory.
	DefaultMaxSSELineBytes = 16 << 20
	// DefaultMaxSSEEventBytes caps the accumulated data payload of a single SSE frame at 16 MiB.
	DefaultMaxSSEEventBytes = 16 << 20
	// DefaultResponseHeaderTimeout bounds how long OpenSSEStream waits for HTTP response headers.
	DefaultResponseHeaderTimeout = 30 * time.Second
	// DefaultStreamIdleTimeout bounds consecutive silent gaps while reading an open SSE stream.
	DefaultStreamIdleTimeout = 60 * time.Second
	defaultErrorBodyTimeout  = 10 * time.Second
	utf8BOM                  = "\xef\xbb\xbf"
	maxStreamRedirects       = 10
	maxStreamErrorBodyBytes  = 1 << 20
)

var (
	defaultStreamTransportOnce sync.Once
	defaultStreamTransport     *http.Transport
)

// SSEEvent represents a single Server-Sent Events frame dispatched on a blank-line boundary.
type SSEEvent struct{ Event, Data, ID string }

// SSEReaderOption configures an SSEReader.
type SSEReaderOption func(*SSEReader)

// WithMaxSSELineBytes overrides the maximum allowed byte length of a single SSE line.
func WithMaxSSELineBytes(limit int) SSEReaderOption {
	return func(r *SSEReader) {
		if limit > 0 {
			r.maxLineBytes = limit
		}
	}
}

// WithMaxSSEEventBytes overrides the maximum accumulated data byte length of a single SSE event frame.
func WithMaxSSEEventBytes(limit int) SSEReaderOption {
	return func(r *SSEReader) {
		if limit > 0 {
			r.maxEventBytes = limit
		}
	}
}

// SSEReader incrementally parses Server-Sent Events across arbitrary chunk boundaries.
type SSEReader struct {
	br            *bufio.Reader
	maxLineBytes  int
	maxEventBytes int
	started       bool
	skipNextLF    bool
	lastID        string
	lineBuf       bytes.Buffer
}

// NewSSEReader constructs an SSEReader reading from r.
func NewSSEReader(r io.Reader, opts ...SSEReaderOption) *SSEReader {
	sr := &SSEReader{
		br:            bufio.NewReaderSize(r, 4096),
		maxLineBytes:  DefaultMaxSSELineBytes,
		maxEventBytes: DefaultMaxSSEEventBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(sr)
		}
	}
	return sr
}

// Next returns the next complete SSEEvent, or io.EOF when the stream ends.
// Unflushed fields lacking a terminating blank line are discarded at EOF per the SSE specification.
func (r *SSEReader) Next() (SSEEvent, error) {
	var eventType string
	var dataBuf strings.Builder
	var hasData bool
	for {
		line, sawEOL, err := r.readLine()
		if err != nil {
			return SSEEvent{}, err
		}
		if !r.started {
			r.started, line = true, strings.TrimPrefix(line, utf8BOM)
		}
		if !sawEOL {
			return SSEEvent{}, io.EOF
		}
		if line == "" {
			if hasData {
				return SSEEvent{Event: eventType, Data: dataBuf.String(), ID: r.lastID}, nil
			}
			eventType = ""
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found && len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch field {
		case "event":
			eventType = value
		case "data":
			extra := len(value)
			if hasData {
				extra++
			}
			if dataBuf.Len()+extra > r.maxEventBytes {
				return SSEEvent{}, fmt.Errorf("%w: SSE event data exceeded %d bytes", ErrProviderStream, r.maxEventBytes)
			}
			if hasData {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(value)
			hasData = true
		case "id":
			if !strings.ContainsRune(value, '\x00') {
				r.lastID = value
			}
		}
	}
}

func (r *SSEReader) readLine() (string, bool, error) {
	r.lineBuf.Reset()
	if r.skipNextLF {
		r.skipNextLF = false
		next, err := r.br.Peek(1)
		if err != nil {
			return "", false, err
		}
		if len(next) == 1 && next[0] == '\n' {
			_, _ = r.br.Discard(1)
		}
	}
	for {
		if r.br.Buffered() == 0 {
			if _, err := r.br.Peek(1); err != nil {
				if r.lineBuf.Len() > 0 && errors.Is(err, io.EOF) {
					return r.lineBuf.String(), false, nil
				}
				return "", false, err
			}
		}
		chunk, _ := r.br.Peek(r.br.Buffered())
		idx := bytes.IndexAny(chunk, "\r\n")
		addLen := len(chunk)
		if idx >= 0 {
			addLen = idx
		}
		if r.lineBuf.Len()+addLen > r.maxLineBytes {
			return "", false, fmt.Errorf("%w: SSE line exceeded %d bytes", ErrProviderStream, r.maxLineBytes)
		}
		r.lineBuf.Write(chunk[:addLen])
		if idx < 0 {
			_, _ = r.br.Discard(len(chunk))
			continue
		}
		_, _ = r.br.Discard(idx + 1)
		if chunk[idx] == '\r' {
			r.skipNextLF = true
		}
		return r.lineBuf.String(), true, nil
	}
}

// StreamClientConfig configures pure net/http streaming without global http.Client.Timeout.
type StreamClientConfig struct {
	HTTPClient                         *http.Client
	ResponseHeaderTimeout, IdleTimeout time.Duration
	MaxSSELineBytes                    int
	MaxSSEEventBytes                   int
	// AllowInsecureHTTP permits sending credentialed requests over plaintext http:// to non-loopback hosts.
	// Loopback hosts (localhost, 127.0.0.0/8, ::1) and unauthenticated http:// requests are always allowed.
	AllowInsecureHTTP bool
}

// HTTPStreamRequest describes an outbound streaming HTTP request (defaulting to POST).
type HTTPStreamRequest struct {
	Provider, Method, URL string
	WireAPI               WireAPI
	Model                 string
	Purpose               UsagePurpose
	Metadata              map[string]string
	Headers               map[string]string
	Body                  []byte
	Auth                  AuthProvider
}

// SSEStream holds an open 2xx HTTP Server-Sent Events stream. Callers must invoke Close.
type SSEStream struct {
	StatusCode     int
	Header         http.Header
	Reader         *SSEReader
	provider       string
	wireAPI        WireAPI
	body           *streamBodyReader
	ownedTransport *http.Transport
}

// OpenSSEStream executes req with http.Client.Timeout disabled (using ResponseHeaderTimeout and
// per-read IdleTimeout), classifies non-2xx responses, and returns an SSEStream.
func OpenSSEStream(ctx context.Context, cfg StreamClientConfig, req HTTPStreamRequest) (*SSEStream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, classifyTransportError(req.Provider, req.WireAPI, "stream request canceled", err)
	}
	httpReq, authHints, err := buildStreamHTTPRequest(ctx, req, cfg.AllowInsecureHTTP)
	if err != nil {
		return nil, err
	}
	client, ownedTransport := wrapStreamHTTPClient(cfg.HTTPClient, cfg.ResponseHeaderTimeout)
	if obs := WireObserverFromContext(ctx); obs != nil {
		baseTr := client.Transport
		if baseTr == nil {
			baseTr = http.DefaultTransport
		}
		client.Transport = &wireObservingRoundTripper{
			base:      baseTr,
			observer:  obs,
			streamReq: req,
			authHints: authHints,
			attempt:   wireAttemptFromContext(ctx),
		}
	}
	closeOwned := func() {
		if ownedTransport != nil {
			ownedTransport.CloseIdleConnections()
		}
	}
	// #nosec G704 -- httpReq.URL is validated as an http(s) endpoint without userinfo in buildStreamHTTPRequest.
	resp, err := client.Do(httpReq)
	if err != nil {
		closeOwned()
		return nil, classifyTransportError(req.Provider, req.WireAPI, "stream request failed", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := readBoundedErrorBody(ctx, resp.Body, errorBodyTimeout(cfg))
		_ = resp.Body.Close()
		closeOwned()
		return nil, ClassifyHTTPStatusError(req.Provider, req.WireAPI, resp.StatusCode, resp.Header, errBody)
	}
	idle := cfg.IdleTimeout
	if idle == 0 {
		idle = DefaultStreamIdleTimeout
	} else if idle < 0 {
		idle = 0
	}
	sb := newStreamBodyReader(ctx, resp.Body, idle)
	return &SSEStream{
		StatusCode: resp.StatusCode, Header: resp.Header.Clone(),
		Reader:   NewSSEReader(sb, WithMaxSSELineBytes(cfg.MaxSSELineBytes), WithMaxSSEEventBytes(cfg.MaxSSEEventBytes)),
		provider: req.Provider, wireAPI: req.WireAPI, body: sb, ownedTransport: ownedTransport,
	}, nil
}

func errorBodyTimeout(cfg StreamClientConfig) time.Duration {
	timeout := defaultErrorBodyTimeout
	if cfg.IdleTimeout > 0 && cfg.IdleTimeout < timeout {
		timeout = cfg.IdleTimeout
	}
	if cfg.ResponseHeaderTimeout > 0 && cfg.ResponseHeaderTimeout < timeout {
		timeout = cfg.ResponseHeaderTimeout
	}
	return timeout
}

func readBoundedErrorBody(ctx context.Context, body io.ReadCloser, timeout time.Duration) []byte {
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r := newStreamBodyReader(readCtx, body, 0)
	defer func() { _ = r.Close() }()
	errBody, _ := io.ReadAll(io.LimitReader(r, maxStreamErrorBodyBytes))
	return errBody
}

// Next reads the next parsed SSEEvent, mapping idle timeouts, cancellations, and transport failures.
func (s *SSEStream) Next() (SSEEvent, error) {
	if s == nil || s.Reader == nil {
		return SSEEvent{}, io.EOF
	}
	ev, err := s.Reader.Next()
	if err == nil || errors.Is(err, io.EOF) {
		return ev, err
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return SSEEvent{}, pe
	}
	if errors.Is(err, ErrProviderStream) {
		return SSEEvent{}, &ProviderError{
			Kind: ProviderErrorStream, Provider: s.provider, WireAPI: s.wireAPI,
			Message: "read SSE stream", Err: err,
		}
	}
	return SSEEvent{}, classifyTransportError(s.provider, s.wireAPI, "read SSE stream", err)
}

// Close releases the underlying HTTP response body, context watcher, and any stream-owned transport pool.
func (s *SSEStream) Close() error {
	if s == nil {
		return nil
	}
	var err error
	if s.body != nil {
		err = s.body.Close()
	}
	if s.ownedTransport != nil {
		s.ownedTransport.CloseIdleConnections()
	}
	return err
}

func buildStreamHTTPRequest(ctx context.Context, req HTTPStreamRequest, allowInsecureHTTP bool) (*http.Request, authRedactionHints, error) {
	invalid := func(msg string, err error) error {
		return &ProviderError{Kind: ProviderErrorInvalidInput, Provider: req.Provider, WireAPI: req.WireAPI, Message: msg, Err: err}
	}
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || u.String() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, authRedactionHints{}, invalid("expected valid http(s) stream endpoint URL without userinfo", nil)
	}
	if u.Scheme == "http" && !allowInsecureHTTP && hasRequestCredentials(req, u) && !isLoopbackHost(u.Hostname()) {
		return nil, authRedactionHints{}, invalid("refusing to send credentials over plaintext http to non-loopback host (set AllowInsecureHTTP to override)", nil)
	}
	method := req.Method
	if method == "" {
		method = http.MethodPost
	}
	var bodyReader io.Reader
	if req.Body != nil {
		bodyReader = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return nil, authRedactionHints{}, invalid("build HTTP request", err)
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if len(req.Body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for k, v := range req.Headers {
		if !isValidHTTPHeaderName(k) || strings.ContainsAny(v, "\r\n") {
			return nil, authRedactionHints{}, invalid(fmt.Sprintf("invalid HTTP header %q", k), nil)
		}
		httpReq.Header.Set(k, v)
	}
	var hints authRedactionHints
	if req.Auth != nil {
		observe := WireObserverFromContext(ctx) != nil
		var (
			preHeaders  http.Header
			preQuery    url.Values
			preDeclared AuthRedactionHints
		)
		if observe {
			preHeaders = httpReq.Header.Clone()
			if httpReq.URL != nil && httpReq.URL.RawQuery != "" {
				preQuery = httpReq.URL.Query()
			}
			if desc, ok := req.Auth.(AuthRedactionDescriber); ok {
				preDeclared = desc.RedactionHints()
			}
		}
		origBody := httpReq.Body
		if err := req.Auth.Apply(ctx, httpReq); err != nil {
			if ctx.Err() != nil {
				return nil, authRedactionHints{}, classifyTransportError(req.Provider, req.WireAPI, "auth interrupted", ctx.Err())
			}
			return nil, authRedactionHints{}, &ProviderError{Kind: ProviderErrorAuth, Provider: req.Provider, WireAPI: req.WireAPI, Message: "apply auth credentials", Err: err}
		}
		if httpReq.Body != origBody {
			if err := normalizeMutatedRequestBody(httpReq); err != nil {
				return nil, authRedactionHints{}, &ProviderError{Kind: ProviderErrorAuth, Provider: req.Provider, WireAPI: req.WireAPI, Message: "read auth-mutated request body", Err: err}
			}
		}
		if observe {
			hints = collectAuthRedactionHints(req.Auth, preDeclared, preHeaders, preQuery, httpReq)
		}
	}
	return httpReq, hints, nil
}

func normalizeMutatedRequestBody(httpReq *http.Request) error {
	if httpReq == nil {
		return nil
	}
	if httpReq.Body == nil || httpReq.Body == http.NoBody {
		httpReq.GetBody = nil
		httpReq.ContentLength = 0
		return nil
	}
	raw, err := io.ReadAll(httpReq.Body)
	_ = httpReq.Body.Close()
	if err != nil {
		return err
	}
	httpReq.Body = io.NopCloser(bytes.NewReader(raw))
	httpReq.ContentLength = int64(len(raw))
	httpReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	return nil
}

func hasRequestCredentials(req HTTPStreamRequest, u *url.URL) bool {
	if req.Auth != nil {
		return true
	}
	if hasSensitiveHeaders(req.Headers) {
		return true
	}
	return u != nil && hasSensitiveQueryCredentials(u.RawQuery)
}

func hasSensitiveQueryCredentials(rawQuery string) bool {
	for rest := rawQuery; rest != ""; {
		var pair string
		if idx := strings.IndexAny(rest, "&;"); idx >= 0 {
			pair, rest = rest[:idx], rest[idx+1:]
		} else {
			pair, rest = rest, ""
		}
		if pair == "" {
			continue
		}
		rawKey, rawVal, hasVal := strings.Cut(pair, "=")
		if !hasVal {
			continue
		}
		if !isSensitiveQueryKey(unescapeQueryPart(rawKey)) {
			continue
		}
		if strings.TrimSpace(unescapeQueryPart(rawVal)) != "" {
			return true
		}
	}
	return false
}

func unescapeQueryPart(raw string) string {
	if unescaped, err := url.QueryUnescape(raw); err == nil {
		return unescaped
	}
	return raw
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().IsLoopback()
	}
	return false
}

func sharedDefaultStreamTransport() *http.Transport {
	defaultStreamTransportOnce.Do(func() {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			cloned := dt.Clone()
			cloned.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
			defaultStreamTransport = cloned
		}
	})
	return defaultStreamTransport
}

func wrapStreamHTTPClient(base *http.Client, headerTimeout time.Duration) (*http.Client, *http.Transport) {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Timeout = 0 // Never apply whole-request timeout to long-lived LLM streams.
	if headerTimeout <= 0 {
		headerTimeout = DefaultResponseHeaderTimeout
	}
	var ownedTransport *http.Transport
	switch tr := client.Transport.(type) {
	case nil:
		if headerTimeout == DefaultResponseHeaderTimeout {
			if shared := sharedDefaultStreamTransport(); shared != nil {
				client.Transport = shared
			} else if http.DefaultTransport != nil {
				client.Transport = &headerTimeoutRoundTripper{base: http.DefaultTransport, timeout: headerTimeout}
			}
		} else if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			cloned := dt.Clone()
			cloned.ResponseHeaderTimeout = headerTimeout
			client.Transport = cloned
			ownedTransport = cloned
		} else if http.DefaultTransport != nil {
			client.Transport = &headerTimeoutRoundTripper{base: http.DefaultTransport, timeout: headerTimeout}
		}
	case *http.Transport:
		if tr.ResponseHeaderTimeout != headerTimeout {
			cloned := tr.Clone()
			cloned.ResponseHeaderTimeout = headerTimeout
			client.Transport = cloned
			ownedTransport = cloned
		}
	default:
		client.Transport = &headerTimeoutRoundTripper{base: tr, timeout: headerTimeout}
	}
	installSameOriginRedirectGuard(&client, maxStreamRedirects)
	return &client, ownedTransport
}

type wireObservingRoundTripper struct {
	base      http.RoundTripper
	observer  WireObserver
	streamReq HTTPStreamRequest
	authHints authRedactionHints
	attempt   int
}

func (rt *wireObservingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return rt.base.RoundTrip(req)
	}
	outReq := req
	var bodyBytes []byte
	if req.Body != nil && req.Body != http.NoBody {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		outReq = req.Clone(req.Context())
		outReq.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		outReq.ContentLength = int64(len(bodyBytes))
		outReq.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyBytes)), nil
		}
	}
	emitHTTPWireRequest(outReq.Context(), rt.observer, rt.streamReq, outReq, bodyBytes, rt.attempt, rt.authHints)
	return rt.base.RoundTrip(outReq)
}

type headerTimeoutRoundTripper struct {
	base    http.RoundTripper
	timeout time.Duration
}

func (rt *headerTimeoutRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.timeout <= 0 {
		return rt.base.RoundTrip(req)
	}
	openCtx, openCancel := context.WithCancel(req.Context())
	var mu sync.Mutex
	var done, timedOut bool
	timer := time.AfterFunc(rt.timeout, func() {
		mu.Lock()
		if !done {
			timedOut = true
			openCancel()
		}
		mu.Unlock()
	})
	resp, err := rt.base.RoundTrip(req.Clone(openCtx))
	mu.Lock()
	done = true
	wasTimeout := timedOut
	mu.Unlock()
	timer.Stop()
	if wasTimeout {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		openCancel()
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, context.DeadlineExceeded
	}
	if err != nil {
		openCancel()
		return nil, err
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: openCancel}
	} else {
		openCancel()
	}
	return resp, nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	once   sync.Once
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.cancel)
	return err
}

func installSameOriginRedirectGuard(client *http.Client, maxRedirects int) {
	origCheck := client.CheckRedirect
	client.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("stopped after too many redirects")
		}
		if len(via) > 0 && !sameOrigin(via[0].URL, nextReq.URL) {
			return fmt.Errorf("cross-origin redirect blocked from %s to %s", urlOrigin(via[0].URL), urlOrigin(nextReq.URL))
		}
		if origCheck != nil {
			return origCheck(nextReq, via)
		}
		return nil
	}
}

type streamBodyReader struct {
	body        io.ReadCloser
	ctx         context.Context
	idleTimeout time.Duration
	stopCtx     func() bool
	closeOnce   sync.Once
	closeErr    error
	timedOut    atomic.Bool
	canceled    atomic.Bool
}

func newStreamBodyReader(ctx context.Context, body io.ReadCloser, idleTimeout time.Duration) *streamBodyReader {
	r := &streamBodyReader{body: body, ctx: ctx, idleTimeout: idleTimeout}
	if ctx != nil {
		r.stopCtx = context.AfterFunc(ctx, func() { r.canceled.Store(true); _ = r.closeBody() })
	}
	return r
}

func (r *streamBodyReader) Read(p []byte) (int, error) {
	if r.ctx != nil && r.ctx.Err() != nil {
		r.canceled.Store(true)
		_ = r.closeBody()
		return 0, r.ctx.Err()
	}
	if r.timedOut.Load() {
		return 0, ErrStreamIdleTimeout
	}
	var timerMu sync.Mutex
	var finished bool
	var timer *time.Timer
	if r.idleTimeout > 0 {
		timer = time.AfterFunc(r.idleTimeout, func() {
			timerMu.Lock()
			defer timerMu.Unlock()
			if !finished {
				r.timedOut.Store(true)
				_ = r.closeBody()
			}
		})
	}
	n, err := r.body.Read(p)
	if timer != nil {
		timerMu.Lock()
		finished = true
		timer.Stop()
		timerMu.Unlock()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if r.timedOut.Load() {
			return n, ErrStreamIdleTimeout
		}
		if r.canceled.Load() && r.ctx != nil && r.ctx.Err() != nil {
			return n, r.ctx.Err()
		}
	}
	return n, err
}

func (r *streamBodyReader) closeBody() error {
	r.closeOnce.Do(func() {
		if r.body != nil {
			r.closeErr = r.body.Close()
		}
	})
	return r.closeErr
}

func (r *streamBodyReader) Close() error {
	if r.stopCtx != nil {
		r.stopCtx()
	}
	return r.closeBody()
}
