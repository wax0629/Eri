package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core/model"
)

func newResponsesContractReq() *model.GenerateRequest {
	spec := testkit.Spec("openai", model.WireAPIOpenAIResponses, "gpt-5")
	spec.Reasoning = true
	spec.ThinkingLevelMap = testkit.ThinkingMap(map[model.ThinkingLevel]string{
		model.ThinkingLevelLow:    "low",
		model.ThinkingLevelMedium: "medium",
		model.ThinkingLevelHigh:   "high",
	})
	return &model.GenerateRequest{
		Model:         spec,
		System:        "be concise",
		Messages:      []model.Message{testkit.UserText("inspect workspace")},
		Tools:         []model.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ThinkingLevel: model.ThinkingLevelMedium,
		Metadata:      map[string]string{"trace": "responses-contract"},
	}
}

func startResponsesSSEServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAIResponsesProviderContract(t *testing.T) {
	t.Parallel()

	textSSE := strings.Join([]string{
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n",
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\"}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"delta\":\"hello \"}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"delta\":\"responses\"}\n\n",
		"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"text\":\"hello responses\"}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":40,\"input_tokens_details\":{\"cached_tokens\":10},\"output_tokens\":12,\"output_tokens_details\":{\"reasoning_tokens\":4}}}}\n\n",
	}, "")

	toolSSE := strings.Join([]string{
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read\",\"arguments\":\"\"}}\n\n",
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":0,\"delta\":\"{\\\"path\\\":\"}\n\n",
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":0,\"delta\":\"\\\"a.go\\\"}\"}\n\n",
		"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"output_index\":0,\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}\n\n",
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_1\",\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":30,\"output_tokens\":10}}}\n\n",
	}, "")

	build := func(withRetry bool) contract.ProviderContract {
		wrap := func(baseURL string, client *http.Client) model.Provider {
			var p model.Provider = model.NewOpenAIResponsesProvider(
				model.WithOpenAIResponsesBaseURL(baseURL),
				model.WithOpenAIResponsesAuth(model.NewBearerAuthProvider("sk-contract-test")),
				model.WithOpenAIResponsesHTTPClient(client),
			)
			if withRetry {
				p = model.NewRetryProvider(p, model.WithRetryBaseDelay(time.Millisecond))
			}
			return p
		}
		return contract.ProviderContract{
			Name:               "openai-responses",
			ExpectedText:       "hello responses",
			ExpectedToolInputs: map[string]json.RawMessage{"call_1": json.RawMessage(`{"path":"a.go"}`)},
			TextStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := startResponsesSSEServer(t, textSSE)
				return wrap(srv.URL, srv.Client()), newResponsesContractReq()
			},
			ToolUseStream: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := startResponsesSSEServer(t, toolSSE)
				return wrap(srv.URL, srv.Client()), newResponsesContractReq()
			},
			PreFirstError: func(t *testing.T) (model.Provider, *model.GenerateRequest) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":{"message":"invalid schema"}}`, http.StatusBadRequest)
				}))
				t.Cleanup(srv.Close)
				return wrap(srv.URL, srv.Client()), newResponsesContractReq()
			},
			ExpectPreFirstError: func(t *testing.T, err error) {
				if !errors.Is(err, model.ErrProviderBadRequest) {
					t.Fatalf("PreFirstError = %v, want ErrProviderBadRequest", err)
				}
			},
			CancelStream: func(t *testing.T) contract.CancelStreamSetup {
				handlerDone := make(chan struct{})
				bodyClosed := make(chan struct{})
				var closeOnce sync.Once
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(handlerDone)
					w.Header().Set("Content-Type", "text/event-stream")
					frame := "event: response.output_text.delta\n" +
						"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"chunk\"}\n\n"
					for range 40 {
						if _, err := io.WriteString(w, frame); err != nil {
							return
						}
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}))
				t.Cleanup(srv.Close)
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err := srv.Client().Transport.RoundTrip(r)
					if resp != nil {
						orig := resp.Body
						resp.Body = struct {
							io.Reader
							io.Closer
						}{orig, closeFunc(func() error {
							closeOnce.Do(func() { close(bodyClosed) })
							return orig.Close()
						})}
					}
					return resp, err
				})
				return contract.CancelStreamSetup{
					Provider:       wrap(srv.URL, &http.Client{Transport: rt}),
					Request:        newResponsesContractReq(),
					WaitFirstEvent: true,
					WaitIdle: func(t *testing.T) {
						select {
						case <-handlerDone:
						case <-time.After(time.Second):
							t.Fatal("server handler leaked after cancel")
						}
						select {
						case <-bodyClosed:
						case <-time.After(time.Second):
							t.Fatal("response body was not closed after cancel")
						}
					},
				}
			},
		}
	}

	t.Run("direct", func(t *testing.T) { contract.RunProviderContract(t, build(false)) })
	t.Run("with_retry_provider", func(t *testing.T) { contract.RunProviderContract(t, build(true)) })
}

func TestOpenAIResponsesFragmentedStreamReasoningAndMultiTool(t *testing.T) {
	t.Parallel()

	streamPayload := strings.Join([]string{
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\",\"summary\":[]}}\n\n",
		"event: response.reasoning_summary_part.added\ndata: {\"type\":\"response.reasoning_summary_part.added\",\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":0}\n\n",
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs_1\",\"output_index\":0,\"delta\":\"step 1\"}\n\n",
		"event: response.reasoning_summary_text.done\ndata: {\"type\":\"response.reasoning_summary_text.done\",\"item_id\":\"rs_1\",\"output_index\":0,\"text\":\"step 1\"}\n\n",
		"event: response.reasoning_summary_part.added\ndata: {\"type\":\"response.reasoning_summary_part.added\",\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":1}\n\n",
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs_1\",\"output_index\":0,\"delta\":\"step 2\"}\n\n",
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\",\"encrypted_content\":\"enc_rs_1\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"step 1\"},{\"type\":\"summary_text\",\"text\":\"step 2\"}]}}\n\n",
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"fc_a\",\"type\":\"function_call\",\"call_id\":\"call_a\",\"name\":\"read\",\"arguments\":\"\"}}\n\n",
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":2,\"item\":{\"id\":\"fc_b\",\"type\":\"function_call\",\"call_id\":\"call_b\",\"name\":\"pwd\",\"arguments\":\"\"}}\n\n",
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_a\",\"output_index\":1,\"delta\":\"{\\\"path\\\":\"}\n\n",
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_b\",\"output_index\":2,\"delta\":\"\"}\n\n",
		"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_a\",\"output_index\":1,\"delta\":\"\\\"go.mod\\\"}\"}\n\n",
		// Omit final arguments on fc_a so ToolUseEnd must be assembled strictly from deltas.
		"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_a\",\"output_index\":1}\n\n",
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":2,\"item\":{\"id\":\"fc_b\",\"type\":\"function_call\",\"call_id\":\"call_b\",\"name\":\"pwd\",\"arguments\":\"\"}}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":500,\"input_tokens_details\":{\"cached_tokens\":300},\"output_tokens\":80,\"output_tokens_details\":{\"reasoning_tokens\":50}}}}\n\n",
	}, "")

	// Stream 3 bytes at a time across arbitrary chunk boundaries.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < len(streamPayload); i += 3 {
			end := min(i+3, len(streamPayload))
			_, _ = io.WriteString(w, streamPayload[i:end])
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)

	p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
	events, err := contract.CollectStream(context.Background(), p, newResponsesContractReq())
	if err != nil {
		t.Fatalf("CollectStream: %v", err)
	}

	var thinking strings.Builder
	var sig string
	toolDeltas := map[string][]string{}
	toolEnds := map[string]string{}
	var gotUsage *model.Usage
	for _, ev := range events {
		switch ev.Type {
		case model.StreamEventThinkingDelta:
			thinking.WriteString(ev.Delta)
		case model.StreamEventThinkingSignature:
			sig = ev.Signature
		case model.StreamEventToolUseDelta:
			toolDeltas[ev.ToolUseID] = append(toolDeltas[ev.ToolUseID], ev.Delta)
		case model.StreamEventToolUseEnd:
			toolEnds[ev.ToolUseID] = string(ev.ToolInput)
		case model.StreamEventUsage:
			gotUsage = ev.Usage
		}
	}
	if thinking.String() != "step 1\n\nstep 2" || sig != `{"id":"rs_1","encrypted_content":"enc_rs_1"}` {
		t.Fatalf("thinking=%q sig=%q", thinking.String(), sig)
	}
	if !reflect.DeepEqual(toolDeltas["call_a"], []string{`{"path":`, `"go.mod"}`}) || len(toolDeltas["call_b"]) != 0 {
		t.Fatalf("toolDeltas = %#v", toolDeltas)
	}
	if toolEnds["call_a"] != `{"path":"go.mod"}` || toolEnds["call_b"] != `{}` {
		t.Fatalf("toolEnds = %#v", toolEnds)
	}
	wantUsage := testkit.UsageWithCache(200, 300, 0, 30, 50)
	if !reflect.DeepEqual(gotUsage, wantUsage) || events[len(events)-1].StopReason != model.StopReasonToolUse {
		t.Fatalf("usage=%#v last=%+v", gotUsage, events[len(events)-1])
	}
}

func TestOpenAIResponsesDoneFallbackAndRetryIntegration(t *testing.T) {
	t.Parallel()

	t.Run("done_only_events_and_response_output_fallback", func(t *testing.T) {
		t.Parallel()
		sse := strings.Join([]string{
			`data: {"type":"response.reasoning_summary_text.done","item_id":"rs_0","output_index":0,"text":"think"}` + "\n\n",
			`data: {"type":"response.output_text.done","item_id":"msg_0","output_index":1,"text":"hello "}` + "\n\n",
			`data: {"type":"response.refusal.done","item_id":"msg_1","output_index":2,"refusal":"refused"}` + "\n\n",
			`data: {"type":"response.content_part.done","item_id":"msg_2","output_index":3,"part":{"type":"output_text","text":" world"}}` + "\n\n",
			`data: {"type":"response.function_call_arguments.done","item_id":"fc_9","output_index":4,"call_id":"call_9","name":"pwd","arguments":"{\"dir\":\".\"}"}` + "\n\n",
			"event: response.completed\n",
			`data: {"type":"response.completed","response":{"status":"completed","output":[{"id":"rs_1","type":"reasoning","encrypted_content":"enc_fallback","summary":[{"type":"summary_text","text":"summary"}]},{"id":"msg_9","type":"message","content":[{"type":"output_text","text":"final answer"}]}],"usage":{"input_tokens":20,"output_tokens":5}}}` + "\n\n",
		}, "")
		srv := startResponsesSSEServer(t, sse)
		p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
		events, err := contract.CollectStream(context.Background(), p, newResponsesContractReq())
		if err != nil {
			t.Fatalf("CollectStream: %v", err)
		}
		var think, text strings.Builder
		var sig, toolArgs string
		for _, ev := range events {
			switch ev.Type {
			case model.StreamEventThinkingDelta:
				think.WriteString(ev.Delta)
			case model.StreamEventThinkingSignature:
				sig = ev.Signature
			case model.StreamEventTextDelta:
				text.WriteString(ev.Delta)
			case model.StreamEventToolUseEnd:
				toolArgs = string(ev.ToolInput)
			}
		}
		if think.String() != "thinksummary" || sig != `{"id":"rs_1","encrypted_content":"enc_fallback"}` || text.String() != "hello refused worldfinal answer" ||
			toolArgs != `{"dir":"."}` || events[len(events)-1].StopReason != model.StopReasonToolUse {
			t.Fatalf("unexpected done-fallback result: think=%q sig=%q text=%q tool=%q events=%+v", think.String(), sig, text.String(), toolArgs, events)
		}
	})

	t.Run("per_part_content_index_deduplication", func(t *testing.T) {
		t.Parallel()
		sse := strings.Join([]string{
			`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_m","type":"reasoning"}}` + "\n\n",
			`data: {"type":"response.reasoning_summary_text.delta","item_id":"rs_m","output_index":0,"summary_index":0,"delta":"sum0"}` + "\n\n",
			`data: {"type":"response.reasoning_text.done","item_id":"rs_m","output_index":0,"content_index":0,"text":"|raw0"}` + "\n\n",
			`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_m","type":"reasoning","summary":[{"type":"summary_text","text":"sum0"},{"type":"summary_text","text":"sum1"}],"content":[{"type":"reasoning_text","text":"|raw0"}]}}` + "\n\n",
			`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_m","type":"message"}}` + "\n\n",
			`data: {"type":"response.output_text.delta","item_id":"msg_m","output_index":1,"content_index":0,"delta":"part0 "}` + "\n\n",
			`data: {"type":"response.output_text.done","item_id":"msg_m","output_index":1,"content_index":0,"text":"part0 "}` + "\n\n",
			`data: {"type":"response.output_text.done","item_id":"msg_m","output_index":1,"content_index":1,"text":"part1 "}` + "\n\n",
			`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_m","type":"message","content":[{"type":"output_text","text":"part0 "},{"type":"output_text","text":"part1 "},{"type":"output_text","text":"part2"}]}}` + "\n\n",
			`data: {"type":"response.completed","response":{"status":"completed","output":[{"id":"rs_m","type":"reasoning","summary":[{"type":"summary_text","text":"sum0"},{"type":"summary_text","text":"sum1"}],"content":[{"type":"reasoning_text","text":"|raw0"}]},{"id":"msg_m","type":"message","content":[{"type":"output_text","text":"part0 "},{"type":"output_text","text":"part1 "},{"type":"output_text","text":"part2"}]}]}}` + "\n\n",
		}, "")
		srv := startResponsesSSEServer(t, sse)
		p := model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(srv.URL), model.WithOpenAIResponsesHTTPClient(srv.Client()))
		events, err := contract.CollectStream(context.Background(), p, newResponsesContractReq())
		if err != nil {
			t.Fatalf("CollectStream: %v", err)
		}
		var think, text strings.Builder
		for _, ev := range events {
			switch ev.Type {
			case model.StreamEventThinkingDelta:
				think.WriteString(ev.Delta)
			case model.StreamEventTextDelta:
				text.WriteString(ev.Delta)
			}
		}
		if text.String() != "part0 part1 part2" || think.String() != "sum0|raw0\n\nsum1" {
			t.Fatalf("per-part dedup mismatch: text=%q think=%q", text.String(), think.String())
		}
	})

	t.Run("retries_pre_first_429_and_failed_but_never_mid_stream", func(t *testing.T) {
		t.Parallel()
		var attempts atomic.Int32
		retrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch attempts.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "0.002")
				http.Error(w, `{"error":{"message":"rate limit"}}`, http.StatusTooManyRequests)
			case 2:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"transient\"}}}\n\n")
			default:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedResponsesSSE(`,"usage":{"input_tokens":10,"output_tokens":2}`))
			}
		}))
		t.Cleanup(retrySrv.Close)

		rp := model.NewRetryProvider(
			model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(retrySrv.URL), model.WithOpenAIResponsesHTTPClient(retrySrv.Client())),
			model.WithMaxRetries(3),
			model.WithRetryBaseDelay(time.Millisecond),
		)
		events, err := contract.CollectStream(context.Background(), rp, newResponsesContractReq())
		if err != nil || attempts.Load() != 3 || events[0].Delta != "ok" {
			t.Fatalf("pre-first retry failed: err=%v attempts=%d events=%+v", err, attempts.Load(), events)
		}

		// Mid-stream EOF after first delta must NOT retry.
		var midAttempts atomic.Int32
		midSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			midAttempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"delta\":\"first\"}\n\n")
		}))
		t.Cleanup(midSrv.Close)
		rpMid := model.NewRetryProvider(
			model.NewOpenAIResponsesProvider(model.WithOpenAIResponsesBaseURL(midSrv.URL), model.WithOpenAIResponsesHTTPClient(midSrv.Client())),
			model.WithMaxRetries(3),
			model.WithRetryBaseDelay(time.Millisecond),
		)
		midEvents, err := contract.CollectStream(context.Background(), rpMid, newResponsesContractReq())
		if err != nil || midAttempts.Load() != 1 || len(midEvents) != 2 || midEvents[1].Type != model.StreamEventError {
			t.Fatalf("mid-stream must not retry: err=%v attempts=%d events=%+v", err, midAttempts.Load(), midEvents)
		}
	})
}
