//go:build eval

package acceptance_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

type recordedSearchReq struct {
	Order  int64
	Method string
	Query  string
	Format string
	Auth   string
}

type stubSearchServer struct {
	URL  string
	mu   sync.Mutex
	reqs []recordedSearchReq
}

func (s *stubSearchServer) Requests() []recordedSearchReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedSearchReq(nil), s.reqs...)
}

func TestA2_SearchFallback(t *testing.T) {
	const (
		tavilySecret = "tvly-eval-secret-000000001234"
		tavilyOKBody = `{"results":[{"title":"Primary Tavily Doc","url":"https://example.org/eri-tavily","content":"verified tavily snippet"}]}`
		searxOKBody  = `{"results":[{"title":"Eri Fallback Doc","url":"https://example.org/eri-fallback","content":"verified fallback snippet"}]}`
		trap202Body  = `{"results":[{"title":"Trap 202 Result","url":"https://example.invalid/trap-202","content":"TRAP_202_MUST_NOT_USE"}]}`
	)

	t.Run("primary_success_attributes_tavily_without_fallback", func(t *testing.T) {
		var seq atomic.Int64
		offlineProxy := harness.NewMockProxy(t, nil)
		primary := newStubSearchServer(t, &seq, http.StatusOK, tavilyOKBody)
		fallback := newStubSearchServer(t, &seq, http.StatusOK, searxOKBody)

		const q = "eri primary tavily query"
		act, srv, home, llm := runSingleSearch(t, q, []string{"Found primary Tavily result."},
			"TAVILY_API_KEY="+tavilySecret,
			"ERI_WEB_SEARCH_ENDPOINT="+primary.URL,
			"SEARXNG_URL="+fallback.URL,
			"ERI_WEB_PROXY="+offlineProxy.URL,
		)
		if act.State != "ACCEPTED" || act.ResultIsError {
			t.Fatalf("search action failed: state=%s is_error=%v output=%q", act.State, act.ResultIsError, act.ResultContent)
		}
		if got := act.ResultMetadata["provider"]; got != "tavily" {
			t.Errorf("result_metadata.provider = %q, want tavily", got)
		}
		if !strings.Contains(act.ResultContent, "provider: tavily") || !strings.Contains(act.ResultContent, "https://example.org/eri-tavily") || !strings.Contains(act.ResultContent, "verified tavily snippet") {
			t.Errorf("unexpected primary search output: %q", act.ResultContent)
		}
		pReqs, fReqs := primary.Requests(), fallback.Requests()
		if len(pReqs) != 1 || len(fReqs) != 0 || len(offlineProxy.Requests()) != 0 {
			t.Fatalf("requests primary=%d fallback=%d proxy=%d, want 1/0/0", len(pReqs), len(fReqs), len(offlineProxy.Requests()))
		}
		if pReqs[0].Method != http.MethodPost || pReqs[0].Query != q || pReqs[0].Auth != "Bearer "+tavilySecret {
			t.Errorf("unexpected primary request: %+v", pReqs[0])
		}
		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
		harness.AssertNoSecretLeak(t, tavilySecret, home.HomeDir, srv.Logs())
	})

	t.Run("auto_mode_fallbacks_on_202_and_429", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			body   string
		}{
			{status: http.StatusAccepted, body: trap202Body},
			{status: http.StatusTooManyRequests, body: `{"error":"rate limited"}`},
		} {
			t.Run(fmt.Sprintf("primary_%d", tc.status), func(t *testing.T) {
				var seq atomic.Int64
				offlineProxy := harness.NewMockProxy(t, nil)
				primary := newStubSearchServer(t, &seq, tc.status, tc.body)
				fallback := newStubSearchServer(t, &seq, http.StatusOK, searxOKBody)

				q := fmt.Sprintf("eri blackbox fallback %d", tc.status)
				act, srv, home, llm := runSingleSearch(t, q, []string{"Found fallback result."},
					"TAVILY_API_KEY="+tavilySecret,
					"ERI_WEB_SEARCH_ENDPOINT="+primary.URL,
					"SEARXNG_URL="+fallback.URL,
					"ERI_WEB_PROXY="+offlineProxy.URL,
				)
				if act.State != "ACCEPTED" || act.ResultIsError {
					t.Fatalf("search action failed: state=%s is_error=%v output=%q", act.State, act.ResultIsError, act.ResultContent)
				}
				if got := act.ResultMetadata["provider"]; got != "searxng" {
					t.Errorf("result_metadata.provider = %q, want searxng", got)
				}
				if !strings.Contains(act.ResultContent, "provider: searxng") ||
					!strings.Contains(act.ResultContent, "https://example.org/eri-fallback") ||
					!strings.Contains(act.ResultContent, "verified fallback snippet") ||
					strings.Contains(act.ResultContent, "TRAP_202_MUST_NOT_USE") {
					t.Errorf("unexpected fallback search output: %q", act.ResultContent)
				}
				pReqs, fReqs := primary.Requests(), fallback.Requests()
				if len(pReqs) != 1 || len(fReqs) != 1 || len(offlineProxy.Requests()) != 0 {
					t.Fatalf("requests primary=%d fallback=%d proxy=%d, want 1/1/0", len(pReqs), len(fReqs), len(offlineProxy.Requests()))
				}
				if pReqs[0].Order >= fReqs[0].Order {
					t.Errorf("expected primary before fallback, got orders %d and %d", pReqs[0].Order, fReqs[0].Order)
				}
				if pReqs[0].Method != http.MethodPost || pReqs[0].Query != q || pReqs[0].Auth != "Bearer "+tavilySecret {
					t.Errorf("unexpected primary request: %+v", pReqs[0])
				}
				if fReqs[0].Method != http.MethodGet || fReqs[0].Query != q || fReqs[0].Format != "json" || fReqs[0].Auth != "" {
					t.Errorf("unexpected fallback request: %+v", fReqs[0])
				}
				llm.AssertDrained(t)
				srv.Stop()
				harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
				harness.AssertNoSecretLeak(t, tavilySecret, home.HomeDir, srv.Logs())
			})
		}
	})

	t.Run("explicit_provider_never_silently_switches", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			body   string
		}{
			{status: http.StatusAccepted, body: trap202Body},
			{status: http.StatusTooManyRequests, body: `{"error":"rate limited"}`},
		} {
			t.Run(fmt.Sprintf("explicit_%d", tc.status), func(t *testing.T) {
				var seq atomic.Int64
				offlineProxy := harness.NewMockProxy(t, nil)
				primary := newStubSearchServer(t, &seq, tc.status, tc.body)
				fallback := newStubSearchServer(t, &seq, http.StatusOK, searxOKBody)

				q := fmt.Sprintf("eri explicit provider %d", tc.status)
				act, srv, home, llm := runSingleSearch(t, q, []string{
					"Blocked by search provider error: cannot proceed.",
					"Confirmed blocked by search provider error.",
				},
					"ERI_WEB_SEARCH_PROVIDER=tavily",
					"TAVILY_API_KEY="+tavilySecret,
					"ERI_WEB_SEARCH_ENDPOINT="+primary.URL,
					"SEARXNG_URL="+fallback.URL,
					"ERI_WEB_PROXY="+offlineProxy.URL,
				)
				if !act.ResultIsError {
					t.Fatalf("expected explicit provider error, got success: %q", act.ResultContent)
				}
				if !strings.Contains(act.ResultContent, strconv.Itoa(tc.status)) ||
					strings.Contains(act.ResultContent, "TRAP_202_MUST_NOT_USE") ||
					strings.Contains(act.ResultContent, "eri-fallback") {
					t.Errorf("expected explicit HTTP %d error without fallback hits, got %q", tc.status, act.ResultContent)
				}
				pReqs, fReqs, proxyReqs := primary.Requests(), fallback.Requests(), offlineProxy.Requests()
				if len(pReqs) != 1 || len(fReqs) != 0 || len(proxyReqs) != 0 {
					t.Errorf("explicit mode requests primary=%d fallback=%d proxy=%d (proxyReqs=%+v), want 1/0/0",
						len(pReqs), len(fReqs), len(proxyReqs), proxyReqs)
				} else if pReqs[0].Query != q || pReqs[0].Auth != "Bearer "+tavilySecret {
					t.Errorf("unexpected explicit primary request: %+v", pReqs[0])
				}
				llm.AssertDrained(t)
				srv.Stop()
				harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
				harness.AssertNoSecretLeak(t, tavilySecret, home.HomeDir, srv.Logs())
			})
		}
	})

	t.Run("auto_mode_all_providers_fail_reports_aggregated_error", func(t *testing.T) {
		var seq atomic.Int64
		offlineProxy := harness.NewMockProxy(t, nil)
		primary := newStubSearchServer(t, &seq, http.StatusTooManyRequests, `{"error":"rate limited"}`)
		fallback := newStubSearchServer(t, &seq, http.StatusAccepted, trap202Body)

		const q = "eri all fail"
		act, srv, home, llm := runSingleSearch(t, q, []string{
			"Blocked by all search providers failing: cannot proceed.",
			"Confirmed all search providers failed.",
		},
			"TAVILY_API_KEY="+tavilySecret,
			"ERI_WEB_SEARCH_ENDPOINT="+primary.URL,
			"SEARXNG_URL="+fallback.URL,
			"ERI_WEB_PROXY="+offlineProxy.URL,
		)
		if !act.ResultIsError {
			t.Fatalf("expected aggregated failure, got success: %q", act.ResultContent)
		}
		pReqs, fReqs := primary.Requests(), fallback.Requests()
		if len(pReqs) != 1 || len(fReqs) != 1 || pReqs[0].Order >= fReqs[0].Order {
			t.Errorf("unexpected provider hit sequence primary=%+v fallback=%+v", pReqs, fReqs)
		}
		if len(offlineProxy.Requests()) < 2 {
			t.Errorf("expected offline proxy to intercept default fallback providers (exa-mcp/duckduckgo), got %+v", offlineProxy.Requests())
		}
		for _, want := range []string{"tavily", "429", "searxng", "202", "exa-mcp", "duckduckgo"} {
			if !strings.Contains(act.ResultContent, want) {
				t.Errorf("aggregated error missing %q: %q", want, act.ResultContent)
			}
		}
		llm.AssertDrained(t)
		srv.Stop()
		harness.AssertNoSecretLeak(t, home.APIKey, home.HomeDir, srv.Logs())
		harness.AssertNoSecretLeak(t, tavilySecret, home.HomeDir, srv.Logs())
	})
}

func newStubSearchServer(t *testing.T, seq *atomic.Int64, status int, body string) *stubSearchServer {
	t.Helper()
	st := &stubSearchServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		order := seq.Add(1)
		query := r.URL.Query().Get("q")
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Query string `json:"query"`
			}
			if json.Unmarshal(raw, &payload) == nil && payload.Query != "" {
				query = payload.Query
			}
		}
		st.mu.Lock()
		st.reqs = append(st.reqs, recordedSearchReq{
			Order:  order,
			Method: r.Method,
			Query:  query,
			Format: r.URL.Query().Get("format"),
			Auth:   r.Header.Get("Authorization"),
		})
		st.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	st.URL = srv.URL
	return st
}

func runSingleSearch(t *testing.T, query string, closings []string, extraEnv ...string) (harness.ActionDTO, *harness.Server, *harness.Home, *harness.MockLLM) {
	t.Helper()
	steps := make([]harness.ScriptStep, 0, 1+len(closings))
	steps = append(steps, harness.ScriptStep{
		ToolCalls: []harness.MockToolCall{{ID: "call_search_1", Name: "search", Args: map[string]any{"query": query}}},
	})
	for _, c := range closings {
		steps = append(steps, harness.ScriptStep{Text: c})
	}
	llm := harness.NewMockLLM(t, steps...)
	home := harness.NewIsolatedHome(t, harness.HomeConfig{BaseURL: llm.URL})
	srv := harness.StartServer(t, home, extraEnv...)
	sessID := srv.CreateSession(t, home.ModelRef)
	run, actions := srv.SendAndWaitRun(t, sessID, "search "+query, 20*time.Second)
	if run.Status != "completed" || len(actions) != 1 {
		t.Fatalf("run status=%s actions=%d, want completed and 1 (err=%s)", run.Status, len(actions), run.ErrorMessage)
	}
	return actions[0], srv, home, llm
}
