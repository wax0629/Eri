package tool_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/tool"
)

const pathSchema = `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`

type stubTool struct {
	name       string
	desc       string
	schema     json.RawMessage
	sideEffect tool.SideEffect
	execFn     func(context.Context, tool.Call) (tool.Result, error)
}

func (s *stubTool) Name() string            { return s.name }
func (s *stubTool) Description() string     { return s.desc }
func (s *stubTool) Schema() json.RawMessage { return s.schema }
func (s *stubTool) SideEffect() tool.SideEffect {
	return s.sideEffect
}
func (s *stubTool) Execute(ctx context.Context, call tool.Call) (tool.Result, error) {
	if s.execFn != nil {
		return s.execFn(ctx, call)
	}
	return tool.Result{Output: "ok:" + call.ToolName}, nil
}

type classifiedStubTool struct {
	*stubTool
	classifyFn func(context.Context, tool.Call) (tool.CallMetadata, error)
}

func (c *classifiedStubTool) ClassifyCall(ctx context.Context, call tool.Call) (tool.CallMetadata, error) {
	return c.classifyFn(ctx, call)
}

func newStubTool(name string, se tool.SideEffect, schema string) *stubTool {
	var raw json.RawMessage
	if schema != "" {
		raw = json.RawMessage(schema)
	}
	return &stubTool{
		name:       name,
		desc:       name + " tool",
		schema:     raw,
		sideEffect: se,
	}
}

func standardToolset() []tool.Tool {
	return []tool.Tool{
		newStubTool("write", tool.SideEffectMutating, pathSchema),
		newStubTool("read", tool.SideEffectReadOnly, pathSchema),
		newStubTool("call_mcp_tool", tool.SideEffectUnknown, `{"type":"object","properties":{"server":{"type":"string"},"tool":{"type":"string"}}}`),
		newStubTool("memory_write", tool.SideEffectMutating, `{"type":"object","properties":{"topic":{"type":"string"}}}`),
		newStubTool("bash", tool.SideEffectMutating, `{"type":"object","properties":{"cmd":{"type":"string"}}}`),
		newStubTool("load_skill", tool.SideEffectReadOnly, `{"type":"object","properties":{"name":{"type":"string"}}}`),
		newStubTool("memory_read", tool.SideEffectReadOnly, `{"type":"object","properties":{"topic":{"type":"string"}}}`),
		newStubTool("read_blob", tool.SideEffectReadOnly, `{"type":"object","properties":{"action_id":{"type":"string"}}}`),
		newStubTool("grep", tool.SideEffectReadOnly, `{"type":"object","properties":{"pattern":{"type":"string"}}}`),
		newStubTool("spawn_subtask", tool.SideEffectMutating, `{"type":"object","properties":{"prompt":{"type":"string"}}}`),
		newStubTool("memory_remote", tool.SideEffectUnknown, `{"type":"object"}`),
	}
}

func registerStandardToolset(t *testing.T, r *tool.Registry) {
	t.Helper()
	if err := r.Register(standardToolset()...); err != nil {
		t.Fatalf("Register(standardToolset) error = %v", err)
	}
}

func defNames(defs []tool.Definition) []string {
	names := make([]string, len(defs))
	for i := range defs {
		names[i] = defs[i].Name
	}
	return names
}

func modelDefNames(defs []model.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i := range defs {
		names[i] = defs[i].Name
	}
	return names
}

// chanToolAndHook verifies reflect.Chan nil detection for both Tool and PolicyHook.
type chanToolAndHook chan struct{}

func (chanToolAndHook) Name() string                { return "chan_tool" }
func (chanToolAndHook) Description() string         { return "channel tool" }
func (chanToolAndHook) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (chanToolAndHook) SideEffect() tool.SideEffect { return tool.SideEffectReadOnly }
func (chanToolAndHook) Execute(_ context.Context, _ tool.Call) (tool.Result, error) {
	return tool.Result{Output: "ok"}, nil
}
func (chanToolAndHook) Evaluate(_ context.Context, _ tool.PolicyRequest) (tool.PolicyDecision, error) {
	return tool.AllowDecision(), nil
}
