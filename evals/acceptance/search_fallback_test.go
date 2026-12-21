//go:build eval

package acceptance_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

func TestA2_SearchFallback(t *testing.T) {
	const (
		tavilySecret = "tvly-eval-secret-000000001234"
		searxOKBody  = `{"results":[{"title":"Eri Fallback Doc","url":"https://example.org/eri-fallback","content":"verified fallback snippet"}]}`
	)
	offlineProxy := harness.NewMockProxy(t, nil)

	t.Run("auto_mode_fallbacks_on_202_and_429", func(t *testing.T) {
		for _, status := range []int{http.StatusAccepted, http.StatusTooManyRequests} {
			t.Run(fmt.Sprintf("primary_%d", status), func(t *testing.T) {
				primaryURL, primaryHits := newStubSearchServer(t, status, "blocked")
				fallbackURL, fallbackHits := newStubSearchServer(t, http.StatusOK, searxOKBody)
				act, srv, home := runSingleSearch(t, "eri blackbox fallback", "Found fallback result.",
					"TAVILY_API_KEY="+tavilySecret,
					"ERI_WEB_SEARCH_ENDPOINT="+primaryURL,
					"SEARXNG_URL="+fallbackURL,
					"ERI_WEB_PROXY="+offlineProxy.URL,
				)
				if act.State != "ACCEPTED" || act.ResultIsError {
					t.Fatalf("search action failed: state=%s is_error=%v output=%q", act.State, act.ResultIsError, act.ResultContent)
				}
				if got := act.ResultMetadata["provider"]; got != "searxng" {
					t.Errorf("result_metadata.provider = %q, want searxng", got)
				}
				if !strings.Contains(act.ResultContent, "provider: searxng") || !strings.Contains(act.ResultContent, "https://example.org/eri-fallback") {
					t.Errorf("unexpected search output: %q", act.ResultContent)
				}
				if primaryHits.Load() != 1 || fallbackHits.Load() != 1 {
					t.Errorf("hits primary=%d fallback=%d, want 1 and 1", primaryHits.Load(), fallbackHits.Load())
				}
				harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
				harness.AssertNoSecretLeak(t, tavilySecret, home.HomeDir, srv.Logs())
			})
		}
	})

	t.Run("explicit_provider_never_silently_switches", func(t *testing.T) {
		for _, status := range []int{http.StatusAccepted, http.StatusTooManyRequests} {
			t.Run(fmt.Sprintf("explicit_%d", status), func(t *testing.T) {
				primaryURL, primaryHits := newStubSearchServer(t, status, "blocked")
				fallbackURL, fallbackHits := newStubSearchServer(t, http.StatusOK, searxOKBody)
				act, _, _ := runSingleSearch(t, "eri explicit provider", "Blocked by search provider error: cannot proceed.",
					"ERI_WEB_SEARCH_PROVIDER=tavily",
					"TAVILY_API_KEY="+tavilySecret,
					"ERI_WEB_SEARCH_ENDPOINT="+primaryURL,
					"SEARXNG_URL="+fallbackURL,
					"ERI_WEB_PROXY="+offlineProxy.URL,
				)
				if !act.ResultIsError {
					t.Fatalf("expected explicit provider error, got success: %q", act.ResultContent)
				}
				if !strings.Contains(act.ResultContent, strconv.Itoa(status)) {
					t.Errorf("expected error output to mention HTTP %d, got %q", status, act.ResultContent)
				}
				if primaryHits.Load() != 1 || fallbackHits.Load() != 0 {
					t.Errorf("hits primary=%d fallback=%d, want 1 and 0", primaryHits.Load(), fallbackHits.Load())
				}
			})
		}
	})

	t.Run("auto_mode_all_providers_fail_reports_aggregated_error", func(t *testing.T) {
		primaryURL, primaryHits := newStubSearchServer(t, http.StatusTooManyRequests, "rate limited")
		fallbackURL, fallbackHits := newStubSearchServer(t, http.StatusAccepted, "challenge")
		act, _, _ := runSingleSearch(t, "eri all fail", "Blocked by all search providers failing: cannot proceed.",
			"TAVILY_API_KEY="+tavilySecret,
			"ERI_WEB_SEARCH_ENDPOINT="+primaryURL,
			"SEARXNG_URL="+fallbackURL,
			"ERI_WEB_PROXY="+offlineProxy.URL,
		)
		if !act.ResultIsError {
			t.Fatalf("expected aggregated failure, got success: %q", act.ResultContent)
		}
		if primaryHits.Load() != 1 || fallbackHits.Load() != 1 {
			t.Errorf("hits primary=%d fallback=%d, want 1 and 1", primaryHits.Load(), fallbackHits.Load())
		}
		if !strings.Contains(act.ResultContent, "tavily") || !strings.Contains(act.ResultContent, "searxng") {
			t.Errorf("expected aggregated error mentioning tavily and searxng, got %q", act.ResultContent)
		}
	})
}

func newStubSearchServer(t *testing.T, status int, body string) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if status == http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits
}

func runSingleSearch(t *testing.T, query, closing string, extraEnv ...string) (harness.ActionDTO, *harness.Server, *harness.Home) {
	t.Helper()
	llm := harness.NewMockLLM(t,
		harness.ScriptStep{
			ToolCalls: []harness.MockToolCall{{ID: "call_search_1", Name: "search", Args: map[string]any{"query": query}}},
		},
		harness.ScriptStep{Text: closing},
	)
	home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
	srv := harness.StartServer(t, home, extraEnv...)
	sessID := srv.CreateSession(t, home.ModelRef)
	run, actions := srv.SendAndWaitRun(t, sessID, "search "+query, 20*time.Second)
	if run.Status != "completed" || len(actions) != 1 {
		t.Fatalf("run status=%s actions=%d, want completed and 1 (err=%s)", run.Status, len(actions), run.ErrorMessage)
	}
	return actions[0], srv, home
}
