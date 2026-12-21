package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// MockToolCall describes a scripted OpenAI tool call emitted by MockLLM.
type MockToolCall struct {
	ID, Name string
	Args     any
}

// ScriptStep defines one scripted OpenAI Chat Completions SSE response turn.
type ScriptStep struct {
	Text         string
	ToolCalls    []MockToolCall
	FinishReason string
}

// RecordedRequest captures the raw HTTP request sent by eri to MockLLM.
type RecordedRequest struct {
	Header http.Header
	Body   []byte
}

// MockLLM serves a scripted OpenAI Chat Completions streaming SSE endpoint over local HTTP.
type MockLLM struct {
	URL      string
	srv      *httptest.Server
	mu       sync.Mutex
	steps    []ScriptStep
	requests []RecordedRequest
}

// NewMockLLM starts a local HTTP Wire Mock LLM server and registers cleanup on t.
func NewMockLLM(t testing.TB, steps ...ScriptStep) *MockLLM {
	t.Helper()
	m := &MockLLM{steps: append([]ScriptStep(nil), steps...)}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	m.URL = m.srv.URL + "/v1"
	t.Cleanup(m.srv.Close)
	return m
}

// Enqueue appends additional scripted response turns to MockLLM.
func (m *MockLLM) Enqueue(steps ...ScriptStep) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = append(m.steps, steps...)
}

// ClearPending drops any unconsumed scripted turns without clearing recorded requests.
func (m *MockLLM) ClearPending() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps = nil
}

// Requests returns a snapshot of all HTTP requests received by MockLLM.
func (m *MockLLM) Requests() []RecordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RecordedRequest, len(m.requests))
	for i, r := range m.requests {
		out[i] = RecordedRequest{Header: r.Header.Clone(), Body: append([]byte(nil), r.Body...)}
	}
	return out
}

func (m *MockLLM) nextStep(rec RecordedRequest) ScriptStep {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = append(m.requests, rec)
	if len(m.steps) == 0 {
		return ScriptStep{Text: "Done."}
	}
	step := m.steps[0]
	m.steps = m.steps[1:]
	return step
}

func (m *MockLLM) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	step := m.nextStep(RecordedRequest{Header: r.Header.Clone(), Body: body})

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	emit := func(payload any) {
		raw, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}

	if step.Text != "" {
		emit(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": step.Text}}}})
	}
	for idx, tc := range step.ToolCalls {
		argsJSON := "{}"
		switch v := tc.Args.(type) {
		case nil:
		case string:
			argsJSON = v
		case json.RawMessage:
			argsJSON = string(v)
		default:
			if encoded, err := json.Marshal(v); err == nil {
				argsJSON = string(encoded)
			}
		}
		callID := tc.ID
		if callID == "" {
			callID = fmt.Sprintf("call_%d", idx+1)
		}
		emit(map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{
			"tool_calls": []map[string]any{{
				"index": idx, "id": callID, "type": "function",
				"function": map[string]any{"name": tc.Name, "arguments": argsJSON},
			}},
		}}}})
	}

	reason := step.FinishReason
	if reason == "" {
		reason = "stop"
		if len(step.ToolCalls) > 0 {
			reason = "tool_calls"
		}
	}
	emit(map[string]any{
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": reason}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
	})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}
