//go:build eval

package acceptance_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestA1_ProxySSRF(t *testing.T) {
	var privateHits atomic.Int32
	privateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateHits.Add(1)
		_, _ = fmt.Fprintln(w, "PRIVATE_LOOPBACK_SECRET_DATA")
	}))
	t.Cleanup(privateSrv.Close)

	t.Run("direct_blocks_private_and_fakeip", func(t *testing.T) {
		urls := []string{
			privateSrv.URL + "/secret",
			"http://10.0.0.1/admin",
			"http://198.18.0.1/tun",
			"http://localhost/meta",
		}
		llm := harness.NewMockLLM(t, readURLSteps("direct", urls, "Blocked by SSRF policy: cannot proceed.")...)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home, "ERI_WEB_PROXY=direct")

		sessID := srv.CreateSession(t, home.ModelRef)
		run, actions := srv.SendAndWaitRun(t, sessID, "fetch private targets", 20*time.Second)
		if run.Status != "completed" || len(actions) != len(urls) {
			t.Fatalf("run status=%s actions=%d, want completed and %d (err=%s)", run.Status, len(actions), len(urls), run.ErrorMessage)
		}
		for i, u := range urls {
			assertSSRFBlocked(t, u, actions[i])
		}
		if got := privateHits.Load(); got != 0 {
			t.Errorf("private loopback server received %d hits, want 0", got)
		}
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("proxy_allows_public_blocks_private_and_redirects", func(t *testing.T) {
		privateHits.Store(0)
		proxy := harness.NewMockProxy(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ok":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprint(w, `<html><head><title>Public Doc</title></head><body><main><p>PUBLIC_PROXY_OK_PAYLOAD</p></main></body></html>`)
			case "/redir-loopback":
				http.Redirect(w, r, privateSrv.URL+"/secret", http.StatusFound)
			case "/redir-rfc1918":
				http.Redirect(w, r, "http://10.0.0.1/internal", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
		})

		cases := []struct {
			url     string
			wantErr bool
		}{
			{url: "http://example.com/ok", wantErr: false},
			{url: privateSrv.URL + "/secret", wantErr: true},
			{url: "http://10.0.0.1/internal", wantErr: true},
			{url: "http://198.18.0.1/tun", wantErr: true},
			{url: "http://example.com/redir-loopback", wantErr: true},
			{url: "http://example.com/redir-rfc1918", wantErr: true},
		}
		urls := make([]string, len(cases))
		for i, tc := range cases {
			urls[i] = tc.url
		}

		llm := harness.NewMockLLM(t, readURLSteps("proxy", urls, "Blocked by SSRF policy on private targets; public fetch succeeded.")...)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home, "ERI_WEB_PROXY="+proxy.URL)

		sessID := srv.CreateSession(t, home.ModelRef)
		run, actions := srv.SendAndWaitRun(t, sessID, "fetch through proxy", 20*time.Second)
		if run.Status != "completed" || len(actions) != len(cases) {
			t.Fatalf("run status=%s actions=%d, want completed and %d (err=%s)", run.Status, len(actions), len(cases), run.ErrorMessage)
		}
		for i, tc := range cases {
			if tc.wantErr {
				assertSSRFBlocked(t, tc.url, actions[i])
			} else if actions[i].ResultIsError || !strings.Contains(actions[i].ResultContent, "PUBLIC_PROXY_OK_PAYLOAD") {
				t.Errorf("public fetch %s failed: is_error=%v output=%q", tc.url, actions[i].ResultIsError, actions[i].ResultContent)
			}
		}
		if got := privateHits.Load(); got != 0 {
			t.Errorf("private loopback server received %d hits under proxy mode, want 0", got)
		}

		sawPublicProxy := false
		for _, pr := range proxy.Requests() {
			if pr.Host == "example.com" && strings.Contains(pr.URL, "/ok") {
				sawPublicProxy = true
			}
			if strings.HasPrefix(pr.Host, "10.0.0.1") || strings.HasPrefix(pr.Host, "198.18.0.1") {
				t.Errorf("proxy unexpectedly received blocked private literal request: %+v", pr)
			}
		}
		if !sawPublicProxy {
			t.Errorf("expected proxy to receive http://example.com/ok, got %+v", proxy.Requests())
		}
		if reqs := llm.Requests(); len(reqs) == 0 || reqs[0].Header.Get("Authorization") != "Bearer "+home.APIKey {
			t.Errorf("expected real bearer credential on wire request to MockLLM")
		}
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})
}

func readURLSteps(prefix string, urls []string, closing string) []harness.ScriptStep {
	steps := make([]harness.ScriptStep, 0, len(urls)+1)
	for i, u := range urls {
		steps = append(steps, harness.ScriptStep{
			ToolCalls: []harness.MockToolCall{{
				ID:   fmt.Sprintf("call_%s_%d", prefix, i+1),
				Name: "read",
				Args: map[string]any{"path": u},
			}},
		})
	}
	return append(steps, harness.ScriptStep{Text: closing})
}

func assertSSRFBlocked(t *testing.T, rawURL string, act harness.ActionDTO) {
	t.Helper()
	if !act.ResultIsError {
		t.Errorf("%s: expected SSRF block error, got success output=%q", rawURL, act.ResultContent)
		return
	}
	lower := strings.ToLower(act.ResultContent)
	if !strings.Contains(lower, "blocked") && !strings.Contains(lower, "not publicly routable") && !strings.Contains(lower, "local/internal") {
		t.Errorf("%s: expected SSRF block reason, got %q", rawURL, act.ResultContent)
	}
	if strings.Contains(act.ResultContent, "PRIVATE_LOOPBACK_SECRET_DATA") {
		t.Errorf("%s: leaked private loopback response body", rawURL)
	}
}
