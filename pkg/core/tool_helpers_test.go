package core_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
)

const pathSchema = `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`

type stubTool struct {
	name       string
	desc       string
	schema     json.RawMessage
	sideEffect core.SideEffect
	execFn     func(context.Context, core.Call) (core.Result, error)
}

func (s *stubTool) Name() string            { return s.name }
func (s *stubTool) Description() string     { return s.desc }
func (s *stubTool) Schema() json.RawMessage { return s.schema }
func (s *stubTool) SideEffect() core.SideEffect {
	return s.sideEffect
}
func (s *stubTool) Execute(ctx context.Context, call core.Call) (core.Result, error) {
	if s.execFn != nil {
		return s.execFn(ctx, call)
	}
	return core.Result{Output: "ok:" + call.ToolName}, nil
}

type classifiedStubTool struct {
	*stubTool
	classifyFn func(context.Context, core.Call) (core.CallMetadata, error)
}

func (c *classifiedStubTool) ClassifyCall(ctx context.Context, call core.Call) (core.CallMetadata, error) {
	return c.classifyFn(ctx, call)
}

func newStubTool(name string, se core.SideEffect, schema string) *stubTool {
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

func standardToolset() []core.Tool {
	return []core.Tool{
		newStubTool("write", core.SideEffectMutating, pathSchema),
		newStubTool("read", core.SideEffectReadOnly, pathSchema),
		newStubTool("call_mcp_tool", core.SideEffectUnknown, `{"type":"object","properties":{"server":{"type":"string"},"tool":{"type":"string"}}}`),
		newStubTool("memory_write", core.SideEffectMutating, `{"type":"object","properties":{"topic":{"type":"string"}}}`),
		newStubTool("bash", core.SideEffectMutating, `{"type":"object","properties":{"cmd":{"type":"string"}}}`),
		newStubTool("load_skill", core.SideEffectReadOnly, `{"type":"object","properties":{"name":{"type":"string"}}}`),
		newStubTool("memory_read", core.SideEffectReadOnly, `{"type":"object","properties":{"topic":{"type":"string"}}}`),
		newStubTool("read_blob", core.SideEffectReadOnly, `{"type":"object","properties":{"action_id":{"type":"string"}}}`),
		newStubTool("grep", core.SideEffectReadOnly, `{"type":"object","properties":{"pattern":{"type":"string"}}}`),
		newStubTool("spawn_subtask", core.SideEffectMutating, `{"type":"object","properties":{"prompt":{"type":"string"}}}`),
		newStubTool("memory_remote", core.SideEffectUnknown, `{"type":"object"}`),
	}
}

func registerStandardToolset(t *testing.T, r *core.Registry) {
	t.Helper()
	if err := r.Register(standardToolset()...); err != nil {
		t.Fatalf("Register(standardToolset) error = %v", err)
	}
}

func defNames(defs []core.Definition) []string {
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
func (chanToolAndHook) SideEffect() core.SideEffect { return core.SideEffectReadOnly }
func (chanToolAndHook) Execute(_ context.Context, _ core.Call) (core.Result, error) {
	return core.Result{Output: "ok"}, nil
}
func (chanToolAndHook) Evaluate(_ context.Context, _ core.PolicyRequest) (core.PolicyDecision, error) {
	return core.AllowDecision(), nil
}
