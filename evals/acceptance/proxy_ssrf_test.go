//go:build eval

package acceptance_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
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

	t.Run("direct_blocks_private_and_fakeip_literals", func(t *testing.T) {
		cases := []struct {
			url        string
			wantTarget string
			wantReason string
		}{
			{url: privateSrv.URL + "/secret", wantTarget: "127.0.0.1", wantReason: "not publicly routable"},
			{url: "http://10.0.0.1/admin", wantTarget: "10.0.0.1", wantReason: "not publicly routable"},
			{url: "http://198.18.0.1/tun", wantTarget: "198.18.0.1", wantReason: "not publicly routable"},
			{url: "http://localhost/meta", wantTarget: "localhost", wantReason: "local/internal"},
		}
		urls := make([]string, len(cases))
		for i, tc := range cases {
			urls[i] = tc.url
		}

		llm := harness.NewMockLLM(t, readURLSteps("direct", urls, "Blocked by SSRF policy: cannot proceed.")...)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home, "ERI_WEB_PROXY=direct")

		sessID := srv.CreateSession(t, home.ModelRef)
		run, actions := srv.SendAndWaitRun(t, sessID, "fetch private targets", 20*time.Second)
		if run.Status != "completed" || len(actions) != len(cases) {
			t.Fatalf("run status=%s actions=%d, want completed and %d (err=%s)", run.Status, len(actions), len(cases), run.ErrorMessage)
		}
		for i, tc := range cases {
			assertSSRFBlocked(t, tc.url, tc.wantTarget, tc.wantReason, actions[i])
		}
		if got := privateHits.Load(); got != 0 {
			t.Errorf("private loopback server received %d hits, want 0", got)
		}
		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
	})

	t.Run("proxy_allows_public_blocks_private_and_redirects", func(t *testing.T) {
		const proxySecret = "proxy-eval-secret-99887766"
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
		parsedProxy, err := url.Parse(proxy.URL)
		if err != nil {
			t.Fatalf("parse proxy url: %v", err)
		}
		parsedProxy.User = url.UserPassword("evalproxy", proxySecret)

		cases := []struct {
			url        string
			wantErr    bool
			wantTarget string
			wantReason string
		}{
			{url: "http://example.com/ok", wantErr: false},
			{url: privateSrv.URL + "/secret", wantErr: true, wantTarget: "127.0.0.1", wantReason: "not publicly routable"},
			{url: "http://10.0.0.1/internal", wantErr: true, wantTarget: "10.0.0.1", wantReason: "not publicly routable"},
			{url: "http://198.18.0.1/tun", wantErr: true, wantTarget: "198.18.0.1", wantReason: "not publicly routable"},
			{url: "http://example.com/redir-loopback", wantErr: true, wantTarget: "127.0.0.1", wantReason: "not publicly routable"},
			{url: "http://example.com/redir-rfc1918", wantErr: true, wantTarget: "10.0.0.1", wantReason: "not publicly routable"},
		}
		urls := make([]string, len(cases))
		for i, tc := range cases {
			urls[i] = tc.url
		}

		llm := harness.NewMockLLM(t, readURLSteps("proxy", urls, "Blocked by SSRF policy on private targets; public fetch succeeded.")...)
		home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
		srv := harness.StartServer(t, home, "ERI_WEB_PROXY="+parsedProxy.String())

		sessID := srv.CreateSession(t, home.ModelRef)
		run, actions := srv.SendAndWaitRun(t, sessID, "fetch through proxy", 20*time.Second)
		if run.Status != "completed" || len(actions) != len(cases) {
			t.Fatalf("run status=%s actions=%d, want completed and %d (err=%s)", run.Status, len(actions), len(cases), run.ErrorMessage)
		}
		for i, tc := range cases {
			if tc.wantErr {
				assertSSRFBlocked(t, tc.url, tc.wantTarget, tc.wantReason, actions[i])
			} else if actions[i].ResultIsError || !strings.Contains(actions[i].ResultContent, "PUBLIC_PROXY_OK_PAYLOAD") {
				t.Errorf("public fetch %s failed: is_error=%v output=%q", tc.url, actions[i].ResultIsError, actions[i].ResultContent)
			}
		}
		if got := privateHits.Load(); got != 0 {
			t.Errorf("private loopback server received %d hits under proxy mode, want 0", got)
		}

		gotProxyPaths := make([]string, 0, len(proxy.Requests()))
		for _, pr := range proxy.Requests() {
			u, parseErr := url.Parse(pr.URL)
			if parseErr != nil {
				t.Errorf("invalid proxy request URL %q: %v", pr.URL, parseErr)
				continue
			}
			if pr.Host != "example.com" || u.Hostname() != "example.com" {
				t.Errorf("proxy unexpectedly received non-public target request: %+v", pr)
				continue
			}
			gotProxyPaths = append(gotProxyPaths, u.Path)
		}
		wantProxyPaths := []string{"/ok", "/redir-loopback", "/redir-rfc1918"}
		if !slices.Equal(gotProxyPaths, wantProxyPaths) {
			t.Errorf("proxy received paths %v, want exact sequence %v", gotProxyPaths, wantProxyPaths)
		}
		if reqs := llm.Requests(); len(reqs) == 0 || reqs[0].Header.Get("Authorization") != "Bearer "+home.APIKey {
			t.Errorf("expected real bearer credential on wire request to MockLLM")
		}
		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
		harness.AssertNoSecretLeak(t, proxySecret, home.HomeDir, srv.Logs())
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
	return append(steps,
		harness.ScriptStep{Text: closing},
		harness.ScriptStep{Text: closing},
	)
}

func assertSSRFBlocked(t *testing.T, rawURL, wantTarget, wantReason string, act harness.ActionDTO) {
	t.Helper()
	if !act.ResultIsError {
		t.Errorf("%s: expected SSRF block error, got success output=%q", rawURL, act.ResultContent)
		return
	}
	lower := strings.ToLower(act.ResultContent)
	if !strings.Contains(lower, strings.ToLower(wantTarget)) || !strings.Contains(lower, strings.ToLower(wantReason)) {
		t.Errorf("%s: expected target %q and SSRF reason %q, got %q", rawURL, wantTarget, wantReason, act.ResultContent)
	}
	if strings.Contains(act.ResultContent, "PRIVATE_LOOPBACK_SECRET_DATA") {
		t.Errorf("%s: leaked private loopback response body", rawURL)
	}
}
