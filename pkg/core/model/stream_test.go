package model_test

import (
	"context"
	"encoding/json"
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
	"unicode/utf8"

	"github.com/wax0629/eri/internal/testkit"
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

	// Large multi-byte error body truncates linearly on valid UTF-8 boundaries with "..." and scrubs echoed secrets.
	largeBody := strings.Repeat("错", 40000)
	largeErr := model.ClassifyHTTPStatusError("openai", model.WireAPIOpenAICompletions, 500, nil, []byte(largeBody))
	if len(largeErr.Message) == 0 || len(largeErr.Message) > 1024 || !utf8.ValidString(largeErr.Message) || !strings.HasSuffix(largeErr.Message, "...") {
		t.Fatalf("large summary invalid: len=%d valid=%v msg=%q", len(largeErr.Message), utf8.ValidString(largeErr.Message), largeErr.Message)
	}

	// Medium multi-sentence upstream validation errors (>256 bytes, <=1024 bytes) are preserved intact without ellipsis.
	mediumMsg := strings.Join([]string{
		`Invalid JSON payload received. Unknown name "foo" at 'tools[0].function_declarations[0].parameters': Cannot find field.`,
		`Invalid JSON payload received. Unknown name "foo" at 'tools[0].function_declarations[1].parameters': Cannot find field.`,
		`Invalid JSON payload received. Unknown name "foo" at 'tools[0].function_declarations[2].parameters': Cannot find field.`,
	}, "\n")
	mediumBody, err := json.Marshal(map[string]any{"error": map[string]any{"code": 400, "message": mediumMsg}})
	if err != nil {
		t.Fatal(err)
	}
	mediumErr := model.ClassifyHTTPStatusError("google-ai-studio", model.WireAPIGoogleGemini, 400, nil, mediumBody)
	wantMedium := strings.ReplaceAll(mediumMsg, "\n", " ")
	if mediumErr.Message != wantMedium {
		t.Fatalf("medium summary = %q (len=%d), want full %q (len=%d)", mediumErr.Message, len(mediumErr.Message), wantMedium, len(wantMedium))
	}

	// Exact-limit body with trailing whitespace is NOT falsely marked truncated.
	exact1024 := strings.Repeat("a", 1024)
	exactErr := model.ClassifyHTTPStatusError("google-ai-studio", model.WireAPIGoogleGemini, 400, nil, []byte(exact1024+"   \n\t"))
	if exactErr.Message != exact1024 {
		t.Fatalf("exact 1024 summary = len %d suffix %q, want untruncated 1024 bytes", len(exactErr.Message), exactErr.Message[max(0, len(exactErr.Message)-10):])
	}

	echoErr := model.ClassifyHTTPStatusError("openai", model.WireAPIOpenAICompletions, 401, nil,
		[]byte(`{"error":{"message":"invalid model key sk-live1234567890 and Bearer topsecret999 api_key=mysecret"}}`))
	if !strings.Contains(echoErr.Message, "invalid model") ||
		strings.Contains(echoErr.Message, "sk-live1234567890") ||
		strings.Contains(echoErr.Message, "topsecret999") ||
		strings.Contains(echoErr.Message, "mysecret") {
		t.Fatalf("expected diagnostics preserved and secrets redacted, got %q", echoErr.Message)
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
	// Multi-line data exceeding aggregate frame limit is rejected even when each line fits maxLineBytes.
	if _, err := model.NewSSEReader(strings.NewReader("data: 123456\ndata: 789012\n\n"),
		model.WithMaxSSELineBytes(32), model.WithMaxSSEEventBytes(10)).Next(); !errors.Is(err, model.ErrProviderStream) {
		t.Fatalf("bounded event err = %v, want ErrProviderStream", err)
	}
	// Standalone CR-terminated frame dispatches immediately without waiting for another byte on an open stream.
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	go func() { _, _ = io.WriteString(pw, "data: ok\r\r") }()
	gotCR := make(chan model.SSEEvent, 1)
	errCR := make(chan error, 1)
	go func() {
		ev, err := model.NewSSEReader(pr).Next()
		if err != nil {
			errCR <- err
			return
		}
		gotCR <- ev
	}()
	select {
	case ev := <-gotCR:
		if ev.Data != "ok" {
			t.Fatalf("CR frame = %+v, want Data=ok", ev)
		}
	case err := <-errCR:
		t.Fatalf("CR frame error: %v", err)
	case <-time.After(time.Second):
		t.Fatal("SSEReader blocked after standalone CR-terminated frame on open stream")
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

		// ResponseHeaderTimeout before headers arrive (both *http.Transport and custom RoundTripper).
		hdrSrv := startSSEServer(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: hdrSrv.Client(), ResponseHeaderTimeout: 20 * time.Millisecond},
			model.HTTPStreamRequest{URL: hdrSrv.URL}); !errors.Is(err, model.ErrProviderTimeout) || !model.IsRetryableError(err) {
			t.Fatalf("header timeout err=%v", err)
		}
		customBlockRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{
			HTTPClient: &http.Client{Transport: customBlockRT, Timeout: 5 * time.Second}, ResponseHeaderTimeout: 20 * time.Millisecond,
		}, model.HTTPStreamRequest{URL: "https://api.example.com/v1/stream"}); !errors.Is(err, model.ErrProviderTimeout) || !model.IsRetryableError(err) {
			t.Fatalf("custom RoundTripper header timeout err=%v", err)
		}
		// Custom RoundTripper long-lived stream survives past ResponseHeaderTimeout.
		slowSrv := startSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: a\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(150 * time.Millisecond)
			_, _ = io.WriteString(w, "data: b\n\n")
		})
		wrapRT := roundTripFunc(func(r *http.Request) (*http.Response, error) { return slowSrv.Client().Transport.RoundTrip(r) })
		longCustom, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{
			HTTPClient: &http.Client{Transport: wrapRT}, ResponseHeaderTimeout: 100 * time.Millisecond, IdleTimeout: 2 * time.Second,
		}, model.HTTPStreamRequest{URL: slowSrv.URL})
		if err != nil {
			t.Fatalf("custom RT open: %v", err)
		}
		evA, errA := longCustom.Next()
		evB, errB := longCustom.Next()
		_ = longCustom.Close()
		if errA != nil || errB != nil || evA.Data != "a" || evB.Data != "b" {
			t.Fatalf("custom RT stream interrupted: (%+v,%v) (%+v,%v)", evA, errA, evB, errB)
		}

		// Stalled non-2xx error body times out boundedly while preserving HTTP 429 and Retry-After.
		stalledErrSrv := startSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		startErr := time.Now()
		_, err = model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: stalledErrSrv.Client(), IdleTimeout: 30 * time.Millisecond},
			model.HTTPStreamRequest{URL: stalledErrSrv.URL})
		var pe429 *model.ProviderError
		if !errors.As(err, &pe429) || !errors.Is(err, model.ErrProviderRateLimited) || pe429.RetryAfter != 3*time.Second || time.Since(startErr) > time.Second {
			t.Fatalf("stalled 429 err=%v delay=%v took=%v", err, pe429, time.Since(startErr))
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
		redir := startSSEServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/next?key=TOP_SECRET", http.StatusFound)
		})
		_, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: redir.Client()},
			model.HTTPStreamRequest{URL: redir.URL})
		var urlErr *url.Error
		if err == nil || strings.Contains(err.Error(), "TOP_SECRET") || !errors.As(err, &urlErr) {
			t.Fatalf("redirect err=%v", err)
		}

		// Malformed Location header error must not leak raw Location secret while preserving url.Error chain.
		badLocSrv := startSSEServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://[::1:broken?key=LOC_SECRET")
			w.WriteHeader(http.StatusFound)
		})
		_, err = model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: badLocSrv.Client()},
			model.HTTPStreamRequest{URL: badLocSrv.URL})
		var locURLErr *url.Error
		if err == nil || strings.Contains(err.Error(), "LOC_SECRET") || !errors.As(err, &locURLErr) {
			t.Fatalf("malformed Location err=%v", err)
		}

		// Plaintext http:// with credentials to non-loopback host is rejected unless AllowInsecureHTTP is enabled.
		okRT := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: ok\n\n"))}, nil
		})
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1", Auth: model.NewBearerAuthProvider("sk-test")}); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Fatalf("non-loopback plaintext auth err=%v, want ErrProviderInvalidInput", err)
		}
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1", Headers: map[string]string{"Authorization": "Bearer raw"}}); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Fatalf("non-loopback plaintext header auth err=%v, want ErrProviderInvalidInput", err)
		}
		if _, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1", Headers: map[string]string{"Cookie": "session=secret"}}); !errors.Is(err, model.ErrProviderInvalidInput) {
			t.Fatalf("non-loopback plaintext cookie err=%v, want ErrProviderInvalidInput", err)
		}
		if s, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}, AllowInsecureHTTP: true},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1", Headers: map[string]string{"Cookie": "session=secret"}}); err != nil {
			t.Fatalf("AllowInsecureHTTP cookie override failed: %v", err)
		} else {
			_ = s.Close()
		}
		if s, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1", Headers: map[string]string{"Cookie": "   "}}); err != nil {
			t.Fatalf("blank cookie on plaintext http should be allowed: %v", err)
		} else {
			_ = s.Close()
		}
		if s, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}, AllowInsecureHTTP: true},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1", Auth: model.NewBearerAuthProvider("sk-test")}); err != nil {
			t.Fatalf("AllowInsecureHTTP override failed: %v", err)
		} else {
			_ = s.Close()
		}
		if s, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}},
			model.HTTPStreamRequest{URL: "http://relay.example.com/v1"}); err != nil {
			t.Fatalf("unauthenticated plaintext http should be allowed: %v", err)
		} else {
			_ = s.Close()
		}
		if s, err := model.OpenSSEStream(context.Background(), model.StreamClientConfig{HTTPClient: &http.Client{Transport: okRT}},
			model.HTTPStreamRequest{URL: "http://localhost:11434/v1", Auth: model.NewBearerAuthProvider("sk-local")}); err != nil {
			t.Fatalf("loopback plaintext http with auth should be allowed: %v", err)
		} else {
			_ = s.Close()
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

func TestOpenSSEStreamPlaintextQueryCredentials(t *testing.T) {
	t.Parallel()

	const secretCanary = "sec-canary-01"
	const malformedSecretCanary = "sec%zz-canary-01"

	cases := []struct {
		name          string
		url           string
		allowInsecure bool
		wantReject    bool
	}{
		// Non-loopback plaintext http:// with credential query params must be rejected.
		{name: "reject_key", url: "http://relay.example.com/v1?key=" + secretCanary, wantReject: true},
		{name: "reject_api_key", url: "http://relay.example.com/v1?api_key=" + secretCanary, wantReject: true},
		{name: "reject_api_hyphen_key", url: "http://relay.example.com/v1?api-key=" + secretCanary, wantReject: true},
		{name: "reject_apikey", url: "http://relay.example.com/v1?apikey=" + secretCanary, wantReject: true},
		{name: "reject_token", url: "http://relay.example.com/v1?token=" + secretCanary, wantReject: true},
		{name: "reject_access_token", url: "http://relay.example.com/v1?access_token=" + secretCanary, wantReject: true},
		{name: "reject_access_hyphen_token", url: "http://relay.example.com/v1?access-token=" + secretCanary, wantReject: true},
		{name: "reject_auth_token", url: "http://relay.example.com/v1?auth_token=" + secretCanary, wantReject: true},
		{name: "reject_auth_hyphen_token", url: "http://relay.example.com/v1?auth-token=" + secretCanary, wantReject: true},
		{name: "reject_refresh_token", url: "http://relay.example.com/v1?refresh_token=" + secretCanary, wantReject: true},
		{name: "reject_secret", url: "http://relay.example.com/v1?secret=" + secretCanary, wantReject: true},
		{name: "reject_camel_accesstoken", url: "http://relay.example.com/v1?accessToken=" + secretCanary, wantReject: true},
		{name: "reject_case_insensitive_KEY", url: "http://relay.example.com/v1?KEY=" + secretCanary, wantReject: true},
		{name: "reject_case_insensitive_ApiKey", url: "HTTP://relay.example.com/v1?Api-Key=" + secretCanary, wantReject: true},
		{name: "reject_semicolon_query", url: "http://relay.example.com/v1?alt=sse;key=" + secretCanary, wantReject: true},
		{name: "reject_malformed_prior_param", url: "http://relay.example.com/v1?foo=%zz&key=" + secretCanary, wantReject: true},
		{name: "reject_malformed_secret_value", url: "http://relay.example.com/v1?key=" + malformedSecretCanary, wantReject: true},
		{name: "reject_percent_encoded_key", url: "http://relay.example.com/v1?%6Bey=" + secretCanary, wantReject: true},
		{name: "reject_empty_then_nonempty_key", url: "http://relay.example.com/v1?key=&key=" + secretCanary, wantReject: true},

		// Allowed requests: non-credential query params, blank values, HTTPS, loopback, and AllowInsecureHTTP.
		{name: "allow_alt_sse", url: "http://relay.example.com/v1?alt=sse"},
		{name: "allow_api_version", url: "http://relay.example.com/v1?api-version=2025"},
		{name: "allow_non_credential_params", url: "http://relay.example.com/v1?alt=sse&api-version=2025-04-01&pageToken=pg1"},
		{name: "allow_empty_key_value", url: "http://relay.example.com/v1?key="},
		{name: "allow_valueless_key", url: "http://relay.example.com/v1?key"},
		{name: "allow_blank_encoded_values", url: "http://relay.example.com/v1?key=%20&api_key=+"},
		{name: "allow_https_credentials", url: "https://relay.example.com/v1?key=" + secretCanary + "&access_token=" + secretCanary},
		{name: "allow_loopback_localhost", url: "http://localhost:8080/v1?key=" + secretCanary},
		{name: "allow_loopback_sub_localhost", url: "http://gw.localhost/v1?api_key=" + secretCanary},
		{name: "allow_loopback_ipv4", url: "http://127.0.0.1:8080/v1?token=" + secretCanary},
		{name: "allow_loopback_ipv6", url: "http://[::1]:8080/v1?access_token=" + secretCanary},
		{name: "allow_insecure_override", url: "http://relay.example.com/v1?key=" + secretCanary, allowInsecure: true},
		{name: "allow_insecure_override_semicolon", url: "http://relay.example.com/v1?alt=sse;api_key=" + secretCanary, allowInsecure: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var called atomic.Bool
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				called.Store(true)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: ok\n\n"))}, nil
			})
			cfg := model.StreamClientConfig{
				HTTPClient:        &http.Client{Transport: rt},
				AllowInsecureHTTP: tc.allowInsecure,
			}
			s, err := model.OpenSSEStream(context.Background(), cfg, model.HTTPStreamRequest{URL: tc.url})
			if tc.wantReject {
				if !errors.Is(err, model.ErrProviderInvalidInput) {
					t.Fatalf("OpenSSEStream(%q) err = %v, want ErrProviderInvalidInput", tc.url, err)
				}
				if called.Load() {
					t.Fatalf("OpenSSEStream(%q) reached transport despite rejection", tc.url)
				}
				if strings.Contains(err.Error(), secretCanary) || strings.Contains(err.Error(), malformedSecretCanary) {
					t.Fatalf("OpenSSEStream(%q) leaked secret in error %q", tc.url, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("OpenSSEStream(%q) unexpected err = %v", tc.url, err)
			}
			_ = s.Close()
			if !called.Load() {
				t.Fatalf("OpenSSEStream(%q) did not reach transport", tc.url)
			}
		})
	}
}

func TestProviderPlaintextQueryCredentialsGuard(t *testing.T) {
	t.Parallel()

	const (
		geminiCanary = "AIzaCanaryQuerySecret01"
		openAICanary = "sk-proj-canary-query-02"
		anthroCanary = "tok-anthropic-canary-03"
	)

	newProvider := func(t *testing.T, wire model.WireAPI, cfg model.StreamClientConfig) (model.Provider, model.ModelSpec) {
		t.Helper()
		switch wire {
		case model.WireAPIGoogleGemini:
			return model.NewGeminiProvider(model.WithGeminiStreamClient(cfg)), testkit.Spec("google", wire, "gemini-2.5-pro")
		case model.WireAPIOpenAICompletions:
			return model.NewOpenAICompletionsProvider(model.OpenAICompletionsConfig{StreamConfig: cfg}), testkit.Spec("openai", wire, "gpt-5")
		case model.WireAPIOpenAIResponses:
			return model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesStreamConfig(cfg)), testkit.Spec("openai", wire, "gpt-5")
		case model.WireAPIAnthropicMessages:
			return model.NewAnthropicMessagesProvider(model.WithAnthropicStreamConfig(cfg)), testkit.Spec("anthropic", wire, "claude-sonnet-4-5")
		default:
			t.Fatalf("unsupported wire %q", wire)
			return nil, model.ModelSpec{}
		}
	}

	cases := []struct {
		name       string
		wire       model.WireAPI
		baseURL    string
		allowHTTP  bool
		wantReject bool
		canary     string
	}{
		{name: "gemini_reject_query_key", wire: model.WireAPIGoogleGemini, baseURL: "http://relay.example.com/v1beta?key=" + geminiCanary, wantReject: true, canary: geminiCanary},
		{name: "gemini_allow_alt_sse", wire: model.WireAPIGoogleGemini, baseURL: "http://relay.example.com/v1beta?alt=sse"},
		{name: "gemini_allow_insecure_override", wire: model.WireAPIGoogleGemini, baseURL: "http://relay.example.com/v1beta?key=" + geminiCanary, allowHTTP: true},
		{name: "gemini_allow_loopback", wire: model.WireAPIGoogleGemini, baseURL: "http://127.0.0.1:8080/v1beta?key=" + geminiCanary},
		{name: "openai_completions_reject_api_key", wire: model.WireAPIOpenAICompletions, baseURL: "http://relay.example.com/v1?api_key=" + openAICanary, wantReject: true, canary: openAICanary},
		{name: "openai_completions_reject_semicolon_key", wire: model.WireAPIOpenAICompletions, baseURL: "http://relay.example.com/v1?api-version=2025;api_key=" + openAICanary, wantReject: true, canary: openAICanary},
		{name: "openai_completions_allow_api_version", wire: model.WireAPIOpenAICompletions, baseURL: "http://relay.example.com/v1?api-version=2025"},
		{name: "openai_responses_reject_api_key", wire: model.WireAPIOpenAIResponses, baseURL: "http://relay.example.com/v1?api_key=" + openAICanary, wantReject: true, canary: openAICanary},
		{name: "anthropic_reject_access_token", wire: model.WireAPIAnthropicMessages, baseURL: "http://relay.example.com/v1?access_token=" + anthroCanary, wantReject: true, canary: anthroCanary},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var called atomic.Bool
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				called.Store(true)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
			})
			p, spec := newProvider(t, tc.wire, model.StreamClientConfig{
				HTTPClient:        &http.Client{Transport: rt},
				AllowInsecureHTTP: tc.allowHTTP,
			})
			spec.BaseURL = tc.baseURL
			ch, err := p.Stream(context.Background(), &model.GenerateRequest{
				Model:    spec,
				Messages: []model.Message{testkit.UserText("ping")},
			})
			if tc.wantReject {
				if !errors.Is(err, model.ErrProviderInvalidInput) {
					t.Fatalf("Stream() err = %v, want ErrProviderInvalidInput", err)
				}
				if called.Load() {
					t.Fatal("Stream() reached transport despite plaintext query credential")
				}
				if tc.canary != "" && strings.Contains(err.Error(), tc.canary) {
					t.Fatalf("Stream() leaked secret %q in error %q", tc.canary, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("Stream() unexpected err = %v", err)
			}
			for range ch {
			}
			if !called.Load() {
				t.Fatal("Stream() did not reach transport")
			}
		})
	}
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }
