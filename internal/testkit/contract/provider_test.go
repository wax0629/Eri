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
	baseURL        string
	client         *http.Client
	onProducerDone func()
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
		defer func() {
			close(ch)
			_ = stream.Close()
			if p.onProducerDone != nil {
				p.onProducerDone()
			}
		}()
		for {
			sseEv, err := stream.Next()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				select {
				case ch <- model.StreamEvent{Type: model.StreamEventError, Error: err.Error(), Err: err}:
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
	return &model.GenerateRequest{
		Model:         testkit.Spec("stub", model.WireAPIOpenAICompletions, "stub-model"),
		System:        "be concise",
		Messages:      []model.Message{testkit.UserText("hi")},
		Tools:         []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
		StopSequences: []string{"STOP"},
		Metadata:      map[string]string{"trace": "contract-1"},
	}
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
		wrap := func(srv *httptest.Server, onDone func()) model.Provider {
			var p model.Provider = &sseStubProvider{baseURL: srv.URL, client: srv.Client(), onProducerDone: onDone}
			if withRetry {
				p = model.NewRetryProvider(p, model.WithRetryBaseDelay(time.Millisecond))
			}
			return p
		}
		return contract.ProviderContract{
			Name: "sse-stub", ExpectedText: "hello world",
			ExpectedToolInputs: map[string]json.RawMessage{"call_1": json.RawMessage(`{"path":"a.go"}`)},
			TextStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := sseSrv(t,
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "hello "},
					model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "world"},
					model.StreamEvent{Type: model.StreamEventUsage, Usage: testkit.UsageNoCache(10, 2, 0)},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
				)
				return wrap(srv, nil), newStubReq()
			},
			ToolUseStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := sseSrv(t,
					model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "call_1", ToolName: "read"},
					model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: "call_1", Delta: `{"path":`},
					model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "call_1", ToolName: "read", ToolInput: json.RawMessage(`{"path":"a.go"}`)},
					model.StreamEvent{Type: model.StreamEventUsage, Usage: testkit.UsageNoCache(10, 4, 0)},
					model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
				)
				return wrap(srv, nil), newStubReq()
			},
			PreFirstError: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
				}))
				t.Cleanup(srv.Close)
				return wrap(srv, nil), newStubReq()
			},
			ExpectPreFirstError: func(t *testing.T, err error) {
				if !errors.Is(err, model.ErrProviderBadRequest) {
					t.Fatalf("PreFirstError = %v, want ErrProviderBadRequest", err)
				}
			},
			CancelStream: func(t *testing.T) contract.CancelStreamSetup {
				handlerDone := make(chan struct{})
				producerDone := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(handlerDone)
					w.Header().Set("Content-Type", "text/event-stream")
					raw, _ := json.Marshal(model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "chunk"})
					frame := "data: " + string(raw) + "\n\n"
					// Flood past both direct (cap 8) and RetryProvider (cap 16) buffers so abandoned readers block producer sends.
					for range 32 {
						if _, err := io.WriteString(w, frame); err != nil {
							return
						}
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}))
				t.Cleanup(srv.Close)
				return contract.CancelStreamSetup{
					Provider: wrap(srv, func() { close(producerDone) }), Request: newStubReq(), WaitFirstEvent: true,
					WaitIdle: func(t *testing.T) {
						select {
						case <-producerDone:
						case <-time.After(time.Second):
							t.Fatal("producer goroutine leaked after cancel")
						}
						select {
						case <-handlerDone:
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
