package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

type sseStubProvider struct {
	baseURL string
	client  *http.Client
}

func (p *sseStubProvider) Name() string { return "stub" }

func (p *sseStubProvider) Stream(ctx context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	_ = model.TransformMessages(req.Messages, req.Model)
	stream, err := model.OpenSSEStream(ctx, model.StreamClientConfig{HTTPClient: p.client, IdleTimeout: time.Second},
		model.HTTPStreamRequest{Provider: "stub", WireAPI: req.Model.WireAPI, URL: p.baseURL + "/stream", Body: []byte(`{}`)})
	if err != nil {
		return nil, err
	}
	ch := make(chan model.StreamEvent, 8)
	go func() {
		defer close(ch)
		defer func() { _ = stream.Close() }()
		for {
			sseEv, err := stream.Next()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				select {
				case ch <- model.StreamEvent{Type: model.StreamEventError, Error: err.Error()}:
				case <-ctx.Done():
				}
				return
			}
			var ev model.StreamEvent
			if json.Unmarshal([]byte(sseEv.Data), &ev) == nil {
				select {
				case ch <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ch, nil
}

func newStubReq() *model.GenerateRequest {
	return &model.GenerateRequest{Model: testkit.Spec("stub", model.WireAPIOpenAICompletions, "stub-model"), Messages: []model.Message{testkit.UserText("hi")}}
}

func sseSrv(t *testing.T, events ...model.StreamEvent) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range events {
			raw, _ := json.Marshal(ev)
			_, _ = io.WriteString(w, "data: "+string(raw)+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProviderContractWithSSEAndRetryWrapper(t *testing.T) {
	t.Parallel()
	build := func(withRetry bool) contract.ProviderContract {
		wrap := func(srv *httptest.Server) model.Provider {
			var p model.Provider = &sseStubProvider{baseURL: srv.URL, client: srv.Client()}
			if withRetry {
				p = model.NewRetryProvider(p, model.WithRetryBaseDelay(time.Millisecond))
			}
			return p
		}
		return contract.ProviderContract{
			Name: "sse-stub", ExpectedText: "hello world",
			TextStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := sseSrv(t,
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "hello "},
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "world"},
					model.StreamEvent{Type: model.StreamEventUsage, Usage: testkit.UsageNoCache(10, 2, 0)},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				)
				return wrap(srv), newStubReq()
			},
			ToolUseStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := sseSrv(t,
					model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "call_1", ToolName: "read"},
					model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: "call_1", Delta: `{"path":`},
					model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "call_1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"a.go"}`)},
					model.StreamEvent{Type: model.StreamEventUsage, Usage: testkit.UsageNoCache(10, 4, 0)},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				)
				return wrap(srv), newStubReq()
			},
			PreFirstError: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
				}))
				t.Cleanup(srv.Close)
				return wrap(srv), newStubReq()
			},
			ExpectPreFirstError: func(t *testing.T, err error) {
				if !errors.Is(err, model.ErrProviderBadRequest) {
					t.Fatalf("PreFirstError = %v, want ErrProviderBadRequest", err)
				}
			},
			CancelStream: func(t *testing.T) contract.CancelStreamSetup {
				done := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					w.Header().Set("Content-Type", "text/event-stream")
					raw, _ := json.Marshal(model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "first"})
					_, _ = io.WriteString(w, "data: "+string(raw)+"\n\n")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}))
				t.Cleanup(srv.Close)
				return contract.CancelStreamSetup{
					Provider: wrap(srv), Request: newStubReq(), WaitFirstEvent: true,
					WaitIdle: func(t *testing.T) {
						select {
						case <-done:
						case <-time.After(time.Second):
							t.Fatal("server handler leaked after cancel")
						}
					},
				}
			},
		}
	}
	t.Run("direct", func(t *testing.T) { contract.RunProviderContract(t, build(false)) })
	t.Run("with_retry_provider", func(t *testing.T) { contract.RunProviderContract(t, build(true)) })
}
