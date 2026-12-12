//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

type e2eEchoTool struct {
	calls atomic.Int32
}

func (t *e2eEchoTool) Name() string                { return "e2e_echo" }
func (t *e2eEchoTool) Description() string         { return "echo tool for offline e2e" }
func (t *e2eEchoTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (t *e2eEchoTool) SideEffect() tool.SideEffect { return tool.SideEffectReadOnly }
func (t *e2eEchoTool) Execute(_ context.Context, call tool.Call) (tool.Result, error) {
	t.calls.Add(1)
	return tool.Result{Output: "echo:" + string(call.Input)}, nil
}

func TestE2ECLIRunWithReplayServer(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "e2e-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("replay", testkit.ProviderCfg(
		"Replay",
		model.WireAPIOpenAICompletions,
		"https://replay.local/v1",
		testkit.ModelCfg("r1"),
	)); err != nil {
		t.Fatal(err)
	}

	replay := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "checking..."},
				{Type: model.StreamEventToolUseStart, ToolUseID: "call_e2e_1", ToolName: "e2e_echo"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "call_e2e_1", ToolName: "e2e_echo", ToolInput: json.RawMessage(`{"k":"v"}`)},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "all-done"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "follow-up-ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})

	echoTool := &e2eEchoTool{}
	rt, err := core.New(
		core.WithHome(home),
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", replay),
		core.WithTools(echoTool),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if err := rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(rt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	if err := core.WriteServerEndpoint(home, core.ServerEndpoint{
		PID:        os.Getpid(),
		Addr:       ts.Listener.Addr().String(),
		InstanceID: rt.Events().InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}

	var out1, err1 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--model", "r1", "run multi-step"}, &out1, &err1); code != 0 {
		t.Fatalf("eri run first turn failed: code=%d stderr=%q", code, err1.String())
	}
	if out1.String() != "checking...\nall-done\n" {
		t.Fatalf("stdout1 = %q, want %q", out1.String(), "checking...\nall-done\n")
	}
	if echoTool.calls.Load() != 1 {
		t.Fatalf("echoTool calls = %d, want 1", echoTool.calls.Load())
	}

	// Discover session via eri ls --json and continue with eri run --session --json.
	var lsOut, lsErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"ls", "--home", home, "--json"}, &lsOut, &lsErr); code != 0 {
		t.Fatalf("eri ls failed: code=%d stderr=%q", code, lsErr.String())
	}
	var sessions []struct {
		ID      string `json:"id"`
		LastRun *struct {
			Status store.RunStatus `json:"status"`
		} `json:"last_run"`
	}
	if err := json.Unmarshal(lsOut.Bytes(), &sessions); err != nil || len(sessions) != 1 {
		t.Fatalf("ls json = (%s, %v), want 1 session", lsOut.String(), err)
	}
	if sessions[0].LastRun == nil || sessions[0].LastRun.Status != store.RunStatusCompleted {
		t.Fatalf("unexpected last run: %+v", sessions[0].LastRun)
	}

	var out2, err2 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"run", "--home", home, "--session", sessions[0].ID, "--json", "continue"}, &out2, &err2); code != 0 {
		t.Fatalf("eri run follow-up failed: code=%d stderr=%q", code, err2.String())
	}
	if !bytes.Contains(out2.Bytes(), []byte(`"follow-up-ok"`)) || !bytes.Contains(out2.Bytes(), []byte(`"run.finished"`)) {
		t.Fatalf("follow-up NDJSON missing expected output: %s", out2.String())
	}
}
