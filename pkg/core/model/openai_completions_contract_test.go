package model_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

func openAISSEServer(t *testing.T, frames []string, chunkBytes int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		payload := strings.Join(frames, "")
		if chunkBytes <= 0 {
			_, _ = io.WriteString(w, payload)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		for i := 0; i < len(payload); i += chunkBytes {
			_, _ = io.WriteString(w, payload[i:min(i+chunkBytes, len(payload))])
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newOpenAIProvider(srv *httptest.Server, cfg model.OpenAICompletionsConfig) *model.OpenAICompletionsProvider {
	if cfg.BaseURL == "" && srv != nil {
		cfg.BaseURL = srv.URL + "/v1"
	}
	if cfg.StreamConfig.HTTPClient == nil && srv != nil {
		cfg.StreamConfig.HTTPClient = srv.Client()
	}
	if cfg.StreamConfig.IdleTimeout == 0 {
		cfg.StreamConfig.IdleTimeout = 2 * time.Second
	}
	return model.NewOpenAICompletionsProvider(cfg)
}

func newBaseOpenAIReq() *model.GenerateRequest {
	return &model.GenerateRequest{
		Model:    testkit.Spec("openai", model.WireAPIOpenAICompletions, "gpt-4.1"),
		System:   "You are concise.",
		Messages: []model.Message{testkit.UserText("hello")},
		Tools:    []model.ToolDefinition{{Name: "read", Description: "Read file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
	}
}

func TestOpenAICompletionsProviderContract(t *testing.T) {
	t.Parallel()
	build := func(withRetry bool) contract.ProviderContract {
		wrap := func(srv *httptest.Server) model.Provider {
			var p model.Provider = newOpenAIProvider(srv, model.OpenAICompletionsConfig{Name: "openai"})
			if withRetry {
				p = model.NewRetryProvider(p, model.WithRetryBaseDelay(time.Millisecond))
			}
			return p
		}
		return contract.ProviderContract{
			Name:               "openai-completions",
			ExpectedText:       "hello world",
			ExpectedToolInputs: map[string]json.RawMessage{"call_1": json.RawMessage(`{"path":"a.go"}`)},
			TextStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := openAISSEServer(t, []string{
					"data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"}}]}\n\n",
					"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}]}\n\n",
					"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n",
					"data: [DONE]\n\n",
				}, 0)
				return wrap(srv), newBaseOpenAIReq()
			},
			ToolUseStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := openAISSEServer(t, []string{
					"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\"}}]}}]}\n\n",
					"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"a.go\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n",
					"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6}}\n\n",
					"data: [DONE]\n\n",
				}, 0)
				return wrap(srv), newBaseOpenAIReq()
			},
			PreFirstError: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":{"message":"invalid schema"}}`, http.StatusBadRequest)
				}))
				t.Cleanup(srv.Close)
				return wrap(srv), newBaseOpenAIReq()
			},
			ExpectPreFirstError: func(t *testing.T, err error) {
				if !errors.Is(err, model.ErrProviderBadRequest) {
					t.Fatalf("PreFirstError = %v, want ErrProviderBadRequest", err)
				}
			},
			CancelStream: func(t *testing.T) contract.CancelStreamSetup {
				handlerDone := make(chan struct{})
				producerDone := make(chan struct{})
				var producerOnce sync.Once
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(handlerDone)
					w.Header().Set("Content-Type", "text/event-stream")
					frame := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n"
					for range 40 {
						if _, err := io.WriteString(w, frame); err != nil {
							return
						}
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}))
				t.Cleanup(srv.Close)
				rawProv := newOpenAIProvider(srv, model.OpenAICompletionsConfig{Name: "openai"})
				model.ConfigureOpenAICompletionsForTest(rawProv, 0, 0, func() {
					producerOnce.Do(func() { close(producerDone) })
				})
				var prov model.Provider = rawProv
				if withRetry {
					prov = model.NewRetryProvider(rawProv, model.WithRetryBaseDelay(time.Millisecond))
				}
				return contract.CancelStreamSetup{
					Provider: prov, Request: newBaseOpenAIReq(), WaitFirstEvent: true,
					WaitIdle: func(t *testing.T) {
						for name, done := range map[string]chan struct{}{"server handler": handlerDone, "stream producer": producerDone} {
							select {
							case <-done:
							case <-time.After(time.Second):
								t.Fatalf("%s leaked after cancel", name)
							}
						}
					},
				}
			},
		}
	}
	t.Run("direct", func(t *testing.T) { contract.RunProviderContract(t, build(false)) })
	t.Run("with_retry_provider", func(t *testing.T) { contract.RunProviderContract(t, build(true)) })
}
