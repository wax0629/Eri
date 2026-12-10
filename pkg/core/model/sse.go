package model

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxSSELineBytes caps a single SSE line at 16 MiB to support large payloads while bounding memory.
	DefaultMaxSSELineBytes = 16 << 20
	// DefaultResponseHeaderTimeout bounds how long OpenSSEStream waits for HTTP response headers.
	DefaultResponseHeaderTimeout = 30 * time.Second
	// DefaultStreamIdleTimeout bounds consecutive silent gaps while reading an open SSE stream.
	DefaultStreamIdleTimeout = 60 * time.Second
	utf8BOM                  = "\xef\xbb\xbf"
	maxStreamRedirects       = 10
	maxStreamErrorBodyBytes  = 1 << 20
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

// SSEReader incrementally parses Server-Sent Events across arbitrary chunk boundaries.
type SSEReader struct {
	br           *bufio.Reader
	maxLineBytes int
	started      bool
	lastID       string
	lineBuf      bytes.Buffer
}

// NewSSEReader constructs an SSEReader reading from r.
func NewSSEReader(r io.Reader, opts ...SSEReaderOption) *SSEReader {
	sr := &SSEReader{br: bufio.NewReaderSize(r, 4096), maxLineBytes: DefaultMaxSSELineBytes}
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
			if next, err := r.br.Peek(1); err == nil && len(next) == 1 && next[0] == '\n' {
				_, _ = r.br.Discard(1)
			}
		}
		return r.lineBuf.String(), true, nil
	}
}

// StreamClientConfig configures pure net/http streaming without global http.Client.Timeout.
type StreamClientConfig struct {
	HTTPClient                         *http.Client
	ResponseHeaderTimeout, IdleTimeout time.Duration
	MaxSSELineBytes                    int
}

// HTTPStreamRequest describes an outbound streaming HTTP request (defaulting to POST).
type HTTPStreamRequest struct {
	Provider, Method, URL string
	WireAPI               WireAPI
	Headers               map[string]string
	Body                  []byte
	Auth                  AuthProvider
}

// SSEStream holds an open 2xx HTTP Server-Sent Events stream. Callers must invoke Close.
type SSEStream struct {
	StatusCode int
	Header     http.Header
	Reader     *SSEReader
	provider   string
	wireAPI    WireAPI
	body       *streamBodyReader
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
	httpReq, err := buildStreamHTTPRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	// #nosec G704 -- httpReq.URL is validated as an http(s) endpoint without userinfo in buildStreamHTTPRequest.
	resp, err := wrapStreamHTTPClient(cfg.HTTPClient, cfg.ResponseHeaderTimeout).Do(httpReq)
	if err != nil {
		return nil, classifyTransportError(req.Provider, req.WireAPI, "stream request failed", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxStreamErrorBodyBytes))
		_ = resp.Body.Close()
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
		Reader: NewSSEReader(sb, WithMaxSSELineBytes(cfg.MaxSSELineBytes)), provider: req.Provider, wireAPI: req.WireAPI, body: sb,
	}, nil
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
	return SSEEvent{}, classifyTransportError(s.provider, s.wireAPI, "read SSE stream", err)
}

// Close releases the underlying HTTP response body and context watcher.
func (s *SSEStream) Close() error {
	if s == nil || s.body == nil {
		return nil
	}
	return s.body.Close()
}

func buildStreamHTTPRequest(ctx context.Context, req HTTPStreamRequest) (*http.Request, error) {
	invalid := func(msg string, err error) error {
		return &ProviderError{Kind: ProviderErrorInvalidInput, Provider: req.Provider, WireAPI: req.WireAPI, Message: msg, Err: err}
	}
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || u.String() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, invalid("expected valid http(s) stream endpoint URL without userinfo", nil)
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
		return nil, invalid("build HTTP request", err)
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")
	if len(req.Body) > 0 {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for k, v := range req.Headers {
		if !isValidHTTPHeaderName(k) || strings.ContainsAny(v, "\r\n") {
			return nil, invalid(fmt.Sprintf("invalid HTTP header %q", k), nil)
		}
		httpReq.Header.Set(k, v)
	}
	if req.Auth != nil {
		if err := req.Auth.Apply(ctx, httpReq); err != nil {
			if ctx.Err() != nil {
				return nil, classifyTransportError(req.Provider, req.WireAPI, "auth interrupted", ctx.Err())
			}
			return nil, &ProviderError{Kind: ProviderErrorAuth, Provider: req.Provider, WireAPI: req.WireAPI, Message: "apply auth credentials", Err: err}
		}
	}
	return httpReq, nil
}

func wrapStreamHTTPClient(base *http.Client, headerTimeout time.Duration) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Timeout = 0 // Never apply whole-request timeout to long-lived LLM streams.
	if headerTimeout <= 0 {
		headerTimeout = DefaultResponseHeaderTimeout
	}
	switch tr := client.Transport.(type) {
	case nil:
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			cloned := dt.Clone()
			cloned.ResponseHeaderTimeout = headerTimeout
			client.Transport = cloned
		}
	case *http.Transport:
		cloned := tr.Clone()
		cloned.ResponseHeaderTimeout = headerTimeout
		client.Transport = cloned
	}
	installSameOriginRedirectGuard(&client, maxStreamRedirects)
	return &client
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
