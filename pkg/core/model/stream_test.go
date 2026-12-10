package model_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
)

type timeoutNetErr struct{ timeout bool }

func (e timeoutNetErr) Error() string   { return "net failure" }
func (e timeoutNetErr) Timeout() bool   { return e.timeout }
func (e timeoutNetErr) Temporary() bool { return e.timeout }

type spyBody struct {
	io.Reader
	closed *atomic.Bool
}

func (b *spyBody) Close() error { b.closed.Store(true); return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func startSSEServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	return srv
}

func TestProviderErrorClassificationAndRetryAfter(t *testing.T) {
	t.Parallel()

	for _, k := range []model.ProviderErrorKind{
		model.ProviderErrorInvalidInput, model.ProviderErrorAuth, model.ProviderErrorBadRequest,
		model.ProviderErrorRateLimited, model.ProviderErrorUpstream, model.ProviderErrorTimeout,
		model.ProviderErrorNetwork, model.ProviderErrorCanceled, model.ProviderErrorStream,
	} {
		if !k.IsValid() {
			t.Errorf("kind %q invalid", k)
		}
	}
	if model.ProviderErrorKind("other").IsValid() {
		t.Error("unexpected valid unknown kind")
	}

	for _, tc := range []struct {
		status    int
		headers   http.Header
		body      string
		wantSent  error
		wantRetry bool
		wantMsg   string
		wantDelay time.Duration
	}{
		{400, nil, `{"error":{"message":"bad schema"}}`, model.ErrProviderBadRequest, false, "bad schema", 0},
		{401, nil, `{"message":"invalid key"}`, model.ErrProviderAuth, false, "invalid key", 0},
		{403, nil, `forbidden`, model.ErrProviderAuth, false, "forbidden", 0},
		{408, nil, "", model.ErrProviderTimeout, true, "Request Timeout", 0},
		{429, http.Header{"Retry-After": {"2.5"}}, `{"error":"rate limit"}`, model.ErrProviderRateLimited, true, "rate limit", 2500 * time.Millisecond},
		{503, http.Header{"Retry-After-Ms": {"750"}}, `<!doctype html><html>503</html>`, model.ErrProviderUpstream, true, "Service Unavailable", 750 * time.Millisecond},
		{302, nil, "", model.ErrProviderUpstream, false, "Found", 0},
	} {
		err := model.ClassifyHTTPStatusError("openai", model.WireAPIOpenAICompletions, tc.status, tc.headers, []byte(tc.body))
		if !errors.Is(err, tc.wantSent) || model.IsRetryableError(err) != tc.wantRetry ||
			err.RetryAfter != tc.wantDelay || !strings.Contains(err.Error(), tc.wantMsg) {
			t.Fatalf("status %d -> err=%v retryable=%v delay=%v", tc.status, err, model.IsRetryableError(err), err.RetryAfter)
		}
	}

	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		hdr  http.Header
		want time.Duration
	}{
		{nil, 0},
		{http.Header{"Retry-After": {"-1"}}, 0},
		{http.Header{"Retry-After": {"NaN"}}, 0},
		{http.Header{"Retry-After": {"999999"}}, 24 * time.Hour},
		{http.Header{"Retry-After": {now.Add(5 * time.Second).Format(http.TimeFormat)}}, 5 * time.Second},
		{http.Header{"Retry-After": {now.Add(-5 * time.Second).Format(http.TimeFormat)}}, 0},
	} {
		if got := model.ParseRetryAfter(tc.hdr, now); got != tc.want {
			t.Errorf("ParseRetryAfter(%v) = %v, want %v", tc.hdr, got, tc.want)
		}
	}

	if model.IsRetryableError(nil) || model.IsRetryableError(context.Canceled) || model.IsRetryableError(timeoutNetErr{false}) {
		t.Fatal("nil, canceled, and non-timeout net.Error must not be retryable")
	}
	for _, err := range []error{context.DeadlineExceeded, model.ErrStreamIdleTimeout, io.EOF, io.ErrUnexpectedEOF, timeoutNetErr{true}} {
		if !model.IsRetryableError(err) {
			t.Errorf("IsRetryableError(%v) = false", err)
		}
	}
}

func TestSSEReaderSpecCasesAndLongLines(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		raw     string
		oneByte bool
		want    []model.SSEEvent
	}{
		{"bom_crlf_comments_multiline_onebyte", "\xef\xbb\xbf: keepalive\r\n\r\nevent: msg\r\nid: 1\r\ndata: a\r\ndata:  b\r\n\r\n", true, []model.SSEEvent{{Event: "msg", Data: "a\n b", ID: "1"}}},
		{"cr_only_empty_data_nul_id", "id: a\x00b\rdata:\r\revent: e\r\ndata\n\n", false, []model.SSEEvent{{Data: ""}, {Event: "e", Data: ""}}},
		{"orphan_event_and_unterminated_tail", "event: orphan\n\ndata: ok\n\ndata: partial\n", false, []model.SSEEvent{{Data: "ok"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var r io.Reader = strings.NewReader(tc.raw)
			if tc.oneByte {
				r = iotest.OneByteReader(r)
			}
			sr := model.NewSSEReader(r)
			var got []model.SSEEvent
			for {
				ev, err := sr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("Next error: %v", err)
				}
				got = append(got, ev)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("event[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}

	longPayload := strings.Repeat("x", 300*1024)
	if ev, err := model.NewSSEReader(strings.NewReader("data: " + longPayload + "\n\n")).Next(); err != nil || len(ev.Data) != len(longPayload) {
		t.Fatalf("long line failed: len=%d err=%v", len(ev.Data), err)
	}
	if _, err := model.NewSSEReader(strings.NewReader("data: 1234567890\n\n"), model.WithMaxSSELineBytes(8)).Next(); !errors.Is(err, model.ErrProviderStream) {
		t.Fatalf("bounded line err = %v, want ErrProviderStream", err)
	}
}

func TestOpenSSEStreamTimeoutsCancelBodyCloseAndRedirects(t *testing.T) {
	t.Parallel()

	t.Run("disables_global_client_timeout", func(t *testing.T) {
		t.Parallel()
		srv := startSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: one\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(25 * time.Millisecond)
			_, _ = io.WriteString(w, "data: two\n\n")
		})
		badClient := srv.Client()
		badClient.Timeout = 5 * time.Millisecond
		stream, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: badClient, IdleTimeout: 500 * time.Millisecond},
			model.HTTPStreamRequest{Provider: "openai", WireAPI: model.WireAPIOpenAICompletions, URL: srv.URL, Body: []byte(`{}`), Auth: model.NewBearerAuthProvider("sk-test-secret")})
		if err != nil {
			t.Fatalf("OpenSSEStream: %v", err)
		}
		defer func() { _ = stream.Close() }()
		ev1, err1 := stream.Next()
		ev2, err2 := stream.Next()
		if err1 != nil || err2 != nil || ev1.Data != "one" || ev2.Data != "two" {
			t.Fatalf("got (%+v,%v) (%+v,%v)", ev1, err1, ev2, err2)
		}
	})

	t.Run("idle_and_header_timeouts_and_cancel", func(t *testing.T) {
		t.Parallel()
		// Idle read timeout closes resp.Body and lets server exit.
		done := make(chan struct{})
		stallSrv := startSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		var bodyClosed atomic.Bool
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := stallSrv.Client().Transport.RoundTrip(r)
			if resp != nil {
				orig := resp.Body
				resp.Body = struct {
					io.Reader
					io.Closer
				}{orig, closeFunc(func() error { bodyClosed.Store(true); return orig.Close() })}
			}
			return resp, err
		})
		stream, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: rt}, IdleTimeout: 25 * time.Millisecond},
			model.HTTPStreamRequest{URL: stallSrv.URL})
		if err != nil {
			t.Fatalf("OpenSSEStream: %v", err)
		}
		defer func() { _ = stream.Close() }()
		if _, err = stream.Next(); !errors.Is(err, model.ErrProviderTimeout) || !errors.Is(err, model.ErrStreamIdleTimeout) || !bodyClosed.Load() {
			t.Fatalf("idle timeout err=%v bodyClosed=%v", err, bodyClosed.Load())
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("server handler leaked after idle timeout")
		}

		// ResponseHeaderTimeout before headers arrive.
		hdrSrv := startSSEServer(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: hdrSrv.Client(), ResponseHeaderTimeout: 20 * time.Millisecond},
			model.HTTPStreamRequest{URL: hdrSrv.URL}); !errors.Is(err, model.ErrProviderTimeout) || !model.IsRetryableError(err) {
			t.Fatalf("header timeout err=%v", err)
		}

		// Mid-stream ctx.Cancel unblocks Next immediately.
		cancelSrv := startSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		ctx, cancel := context.WithCancel(context.Background())
		s2, err := model.OpenSSEStream(ctx, model.StreamClientConfig{HTTPClient: cancelSrv.Client()}, model.HTTPStreamRequest{URL: cancelSrv.URL})
		if err != nil {
			t.Fatalf("OpenSSEStream: %v", err)
		}
		defer func() { _ = s2.Close() }()
		time.AfterFunc(20*time.Millisecond, cancel)
		if _, err := s2.Next(); !errors.Is(err, model.ErrProviderCanceled) || model.IsRetryableError(err) {
			t.Fatalf("cancel err=%v", err)
		}
	})

	t.Run("validation_redirect_and_redaction", func(t *testing.T) {
		t.Parallel()
		var closed429 atomic.Bool
		rt429 := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"2"}}, Body: &spyBody{strings.NewReader(`{"error":"slow"}`), &closed429}}, nil
		})
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: rt429}},
			model.HTTPStreamRequest{URL: "https://api.example.com/v1/chat"}); !errors.Is(err, model.ErrProviderRateLimited) || !closed429.Load() {
			t.Fatalf("429 err=%v closed=%v", err, closed429.Load())
		}

		target := startSSEServer(t, func(_ http.ResponseWriter, _ *http.Request) { t.Error("cross-origin redirect reached target") })
		redir := startSSEServer(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) })
		_, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: redir.Client()},
			model.HTTPStreamRequest{URL: redir.URL + "?key=TOP_SECRET"})
		var urlErr *url.Error
		if err == nil || strings.Contains(err.Error(), "TOP_SECRET") || !errors.As(err, &urlErr) {
			t.Fatalf("redirect err=%v", err)
		}

		for _, req := range []model.HTTPStreamRequest{
			{URL: ""},
			{URL: "https://user:pass@example.com/v1"},
			{URL: "ftp://example.com/v1"},
			{URL: "https://example.com/v1", Headers: map[string]string{"Bad Header": "x"}},
			{URL: "https://example.com/v1", Headers: map[string]string{"X-Test": "a\r\nb"}},
		} {
			if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{}, req); !errors.Is(err, model.ErrProviderInvalidInput) {
				t.Errorf("req %+v -> err=%v", req, err)
			}
		}
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{},
			model.HTTPStreamRequest{URL: "https://example.com/v1", Auth: model.NewBearerAuthProvider("")}); !errors.Is(err, model.ErrProviderAuth) {
			t.Errorf("empty auth err=%v", err)
		}
	})
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }
