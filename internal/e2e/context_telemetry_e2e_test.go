//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/telemetry"
)

type e2ePayloadTool struct{}

func (e2ePayloadTool) Name() string                { return "e2e_payload" }
func (e2ePayloadTool) Description() string         { return "emit deterministic sized payload for e2e" }
func (e2ePayloadTool) Schema() json.RawMessage     { return json.RawMessage(`{"type":"object"}`) }
func (e2ePayloadTool) SideEffect() core.SideEffect { return core.SideEffectReadOnly }
func (e2ePayloadTool) Execute(_ context.Context, call core.Call) (core.Result, error) {
	var in struct {
		Tag   string `json:"tag"`
		Bytes int    `json:"bytes"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return core.Result{Output: err.Error(), IsError: true}, nil
	}
	hdr, ftr := "HEADER_"+in.Tag+"\n", "\nFOOTER_"+in.Tag
	if in.Bytes <= len(hdr)+len(ftr) {
		return core.Result{Output: hdr[:min(in.Bytes, len(hdr))]}, nil
	}
	need, line := in.Bytes-len(hdr)-len(ftr), "line_"+in.Tag+"_0123456789abcdef0123456789abcdef\n"
	return core.Result{Output: hdr + strings.Repeat(line, need/len(line)) + strings.Repeat("x", need%len(line)) + ftr}, nil
}

type (
	ctxTelSessionDTO struct {
		e2eSessionDTO
		ThinkingLevel model.ThinkingLevel `json:"thinking_level"`
		Metadata      map[string]any      `json:"metadata"`
	}
	ctxTelMessageDTO struct {
		e2eMessageDTO
		Metadata map[string]any `json:"metadata"`
	}
	ctxTelCompactDTO struct {
		Compacted    bool                     `json:"compacted"`
		Reason       string                   `json:"reason"`
		Compaction   *ctxmod.CompactionRecord `json:"compaction"`
		BeforeTokens int64                    `json:"before_tokens"`
		AfterTokens  int64                    `json:"after_tokens"`
		Usage        *model.Usage             `json:"usage"`
		Cost         *model.Cost              `json:"cost"`
	}
	ctxTelHandoffDTO struct {
		Session        ctxTelSessionDTO `json:"session"`
		HandoffSummary string           `json:"handoff_summary"`
		Usage          *model.Usage     `json:"usage"`
		Cost           *model.Cost      `json:"cost"`
	}
	ctxToolCall struct {
		id, name string
		args     json.RawMessage
	}
	ctxTelEnv struct {
		home, workDir, baseURL string
		host                   *cli.HostRuntime
		api                    *e2eAPIClient
	}
	ctxTelEnvCfg struct {
		hostOpts   cli.HostOptions
		coreOpts   []core.Option
		models     []model.ModelConfig
		defaultRef string
		provider   model.Provider
	}
)

func ctxModelCfg(id string, window, maxOut int) model.ModelConfig {
	rTrue := true
	return model.ModelConfig{
		ID: id, ContextWindow: window, MaxOutput: maxOut, Reasoning: &rTrue, DefaultThinking: model.ThinkingLevelMedium,
		ThinkingLevelMap: testkit.ThinkingMap(map[model.ThinkingLevel]string{
			model.ThinkingLevelOff: "none", model.ThinkingLevelLow: "low", model.ThinkingLevelMedium: "medium", model.ThinkingLevelHigh: "high",
		}),
		Pricing: testkit.Pricing(model.PricingSourceConfigured, 2.0, 0.5, 2.5, 8.0),
	}
}

func newCtxTelEnv(t *testing.T, cfg ctxTelEnvCfg) *ctxTelEnv {
	t.Helper()
	home, workDir := filepath.Join(t.TempDir(), "eri-home"), filepath.Join(t.TempDir(), "eri-ws")
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatal(err)
	}
	models := cfg.models
	if len(models) == 0 {
		models = []model.ModelConfig{ctxModelCfg("ctx1", 24000, 2048)}
	}
	defRef := cfg.defaultRef
	if defRef == "" {
		defRef = "replay/" + models[0].ID
	}
	coreOpts := []core.Option{core.WithDefaultModel(defRef), core.WithWorkerCount(1), core.WithPollInterval(10 * time.Millisecond), core.WithTools(e2ePayloadTool{})}
	if cfg.provider != nil {
		coreOpts = append(coreOpts, core.WithProvider("replay", cfg.provider))
	}
	host, err := cli.NewHostRuntimeWithOptions(home, cfg.hostOpts, append(coreOpts, cfg.coreOpts...)...)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})
	if cfg.provider != nil {
		if err := host.Runtime.Models().UpsertProvider("replay", model.ProviderConfig{
			Name: "Replay", WireAPI: model.WireAPIOpenAICompletions, BaseURL: "https://replay.local/v1", Models: models,
		}); err != nil {
			t.Fatalf("UpsertProvider: %v", err)
		}
	}
	srv, err := server.New(host.Runtime, server.WithWorkspace(host.Workspace), server.WithProcesses(host.Processes), server.WithGit(host.Git), server.WithContext(host.Context), server.WithTelemetry(host.Telemetry))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := host.Runtime.Start(context.Background()); err != nil {
		srv.Close()
		t.Fatalf("Runtime.Start: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { srv.Close(); ts.Close() })
	return &ctxTelEnv{home: home, workDir: workDir, baseURL: ts.URL, host: host, api: newE2EAPIClient(ts.URL)}
}

func (e *ctxTelEnv) createSession(t *testing.T, body map[string]any) (ctxTelSessionDTO, http.Header) {
	t.Helper()
	raw, hdr := e.api.doJSON(t, http.MethodPost, "/api/sessions", body, http.StatusCreated)
	return mustDecodeJSON[ctxTelSessionDTO](t, raw), hdr
}

func (e *ctxTelEnv) sendAndWait(t *testing.T, sessionID, key, text string) e2eRunDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodPost, "/api/sessions/"+sessionID+"/messages", map[string]any{"idempotency_key": key, "text": text}, http.StatusAccepted)
	sent := mustDecodeJSON[e2eSendMessageDTO](t, raw)
	runID, _ := waitE2ERunTerminalWithTimeout(t, e.api, sessionID, sent.EventID, 20*time.Second)
	rawRun, _ := e.api.doJSON(t, http.MethodGet, "/api/runs/"+runID, nil, http.StatusOK)
	return mustDecodeJSON[e2eRunDTO](t, rawRun)
}

func (e *ctxTelEnv) mustSendOK(t *testing.T, sessionID, key, text string) e2eRunDTO {
	t.Helper()
	r := e.sendAndWait(t, sessionID, key, text)
	if r.Status != store.RunStatusCompleted {
		t.Fatalf("run %s status=%s err=%q", key, r.Status, r.ErrorMessage)
	}
	return r
}

func (e *ctxTelEnv) compact(t *testing.T, sessionID string, body map[string]any) ctxTelCompactDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodPost, "/api/sessions/"+sessionID+"/compact", body, http.StatusOK)
	return mustDecodeJSON[ctxTelCompactDTO](t, raw)
}

func (e *ctxTelEnv) handoff(t *testing.T, sessionID string, body map[string]any) ctxTelHandoffDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodPost, "/api/sessions/"+sessionID+"/handoff", body, http.StatusCreated)
	return mustDecodeJSON[ctxTelHandoffDTO](t, raw)
}

func (e *ctxTelEnv) listMessages(t *testing.T, sessionID string) []ctxTelMessageDTO {
	t.Helper()
	raw, _ := e.api.doJSON(t, http.MethodGet, "/api/sessions/"+sessionID+"/messages?limit=200", nil, http.StatusOK)
	return mustDecodeJSON[struct {
		Items []ctxTelMessageDTO `json:"items"`
	}](t, raw).Items
}

func (e *ctxTelEnv) openSessionSSE(t *testing.T, hdr http.Header, sessionID string) *e2eSSEStream {
	t.Helper()
	c := parseSnapshotCursor(t, hdr)
	sse, _ := openE2ESSE(t, e.baseURL, url.Values{"after_seq": {strconv.FormatUint(c.Seq, 10)}, "instance_id": {c.InstanceID}, "session_id": {sessionID}}, "")
	t.Cleanup(sse.Close)
	return sse
}

func (e *ctxTelEnv) seedTextTurns(t *testing.T, sessID string, n, repeat int) {
	t.Helper()
	ctx := context.Background()
	for i := range n {
		for _, m := range []store.StoredMessage{
			{SessionID: sessID, Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: fmt.Sprintf("u%d %s", i, strings.Repeat("context-payload-0123456789abcdef\n", repeat))}}},
			{SessionID: sessID, Role: model.RoleAssistant, StopReason: model.StopReasonStop, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "ack"}}},
		} {
			if _, err := e.host.Store.AppendMessage(ctx, m); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func mustRawJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal e2e json: %v", err))
	}
	return raw
}

func assertSlice2DCapabilities(t *testing.T, api *e2eAPIClient) {
	t.Helper()
	rawCaps, _ := api.doJSON(t, http.MethodGet, "/api/capabilities", nil, http.StatusOK)
	mods := mustDecodeJSON[server.Capabilities](t, rawCaps).Modules
	if !slices.IsSorted(mods) || len(slices.Compact(slices.Clone(mods))) != len(mods) || slices.Contains(mods, "") ||
		!slices.Contains(mods, ctxmod.CapabilityModule) || !slices.Contains(mods, telemetry.CapabilityModule) {
		t.Fatalf("GET /api/capabilities invalid or missing context/telemetry: %v", mods)
	}
}

func assertTelemetryCaptureSetting(t *testing.T, api *e2eAPIClient, method string, body any, want bool) {
	t.Helper()
	raw, _ := api.doJSON(t, method, "/api/telemetry/settings", body, http.StatusOK)
	if got := mustDecodeJSON[struct {
		DetailCaptureEnabled *bool `json:"detail_capture_enabled"`
	}](t, raw).DetailCaptureEnabled; got == nil || *got != want {
		t.Fatalf("%s /api/telemetry/settings = %s, want %v", method, raw, want)
	}
}

func verifyRealEriServeSlice2DRoutes(t *testing.T) {
	t.Helper()
	serveHome := filepath.Join(t.TempDir(), "real-serve-2d-home")
	serveCtx, cancelServe := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(serveCtx, []string{"serve", "--home", serveHome, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()
	var waitOnce sync.Once
	var exitCode int
	var exited bool
	stopAndWait := func() (int, bool) {
		waitOnce.Do(func() {
			cancelServe()
			select {
			case exitCode = <-doneCh:
				exited = true
			case <-time.After(5 * time.Second):
			}
		})
		return exitCode, exited
	}
	t.Cleanup(func() {
		if code, ok := stopAndWait(); !ok {
			t.Error("eri serve did not exit within 5s on cleanup")
		} else if code != 0 {
			t.Errorf("eri serve exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	})
	var ep core.ServerEndpoint
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if got, err := core.ReadServerEndpoint(serveHome); err == nil && got.Addr != "" {
			ep = got
			break
		}
		select {
		case code := <-doneCh:
			waitOnce.Do(func() { exitCode, exited = code, true })
			t.Fatalf("eri serve exited early with code %d (stderr=%q)", code, stderr.String())
		case <-time.After(15 * time.Millisecond):
		}
	}
	if ep.Addr == "" {
		if code, ok := stopAndWait(); !ok {
			t.Fatal("eri serve did not publish server.json and timed out stopping")
		} else {
			t.Fatalf("eri serve did not publish server.json (exit=%d stderr=%q)", code, stderr.String())
		}
	}
	api := newE2EAPIClient("http://" + ep.Addr)
	assertSlice2DCapabilities(t, api)
	assertTelemetryCaptureSetting(t, api, http.MethodGet, nil, true)
	rawSess, _ := api.doJSON(t, http.MethodPost, "/api/sessions", map[string]any{"title": "RealServe2D"}, http.StatusCreated)
	sessID := mustDecodeJSON[e2eSessionDTO](t, rawSess).ID
	for _, path := range []string{"/compact", "/handoff"} {
		rawErr, _ := api.doJSON(t, http.MethodPost, "/api/sessions/"+sessID+path, map[string]any{}, http.StatusBadRequest)
		if code := mustDecodeJSON[struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}](t, rawErr).Error.Code; code != "invalid_input" {
			t.Fatalf("real eri serve POST %s error code = %q, want invalid_input", path, code)
		}
	}
}

var blobRefRe = regexp.MustCompile(`blob://act_[0-9a-f]+`)

func expectedRedactedWireBody(raw []byte, secrets ...string) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			out.WriteByte(raw[i])
			i++
			continue
		}
		j := i + 1
		for j < len(raw) && raw[j] != '"' {
			if raw[j] == '\\' {
				j += 2
			} else {
				j++
			}
		}
		if j < len(raw) {
			j++
		}
		seg, changed := raw[i:j], false
		for _, s := range secrets {
			if bytes.Contains(seg, []byte(s)) {
				seg, changed = bytes.ReplaceAll(seg, []byte(s), []byte(telemetry.RedactedValue)), true
			}
		}
		if changed {
			// Telemetry re-encodes only modified JSON strings with SetEscapeHTML(false).
			seg = bytes.ReplaceAll(bytes.ReplaceAll(bytes.ReplaceAll(seg, []byte(`\u003c`), []byte("<")), []byte(`\u003e`), []byte(">")), []byte(`\u0026`), []byte("&"))
		}
		out.Write(seg)
		i = j
	}
	return out.Bytes()
}

func ctxUsage(in, out int64) *model.Usage {
	return &model.Usage{UncachedInputTokens: in, OutputTokens: out}
}

func emitToolTurn(usage *model.Usage, calls ...ctxToolCall) (<-chan model.StreamEvent, error) {
	evs := make([]model.StreamEvent, 0, len(calls)*3+1)
	for _, c := range calls {
		evs = append(evs,
			model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: c.id, ToolName: c.name},
			model.StreamEvent{Type: model.StreamEventToolUseDelta, ToolUseID: c.id, Delta: string(c.args)},
			model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: c.id, ToolName: c.name, ToolInput: c.args},
		)
	}
	return emitE2ESingleTurn(append(evs, model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse, Usage: usage})...)
}

func emitTextTurn(text string, stop model.StopReason, usage *model.Usage) (<-chan model.StreamEvent, error) {
	return emitE2ESingleTurn(
		model.StreamEvent{Type: model.StreamEventTextDelta, Delta: text},
		model.StreamEvent{Type: model.StreamEventDone, StopReason: stop, Usage: usage},
	)
}

func flattenReqText(req *model.GenerateRequest) string {
	var b strings.Builder
	b.WriteString(req.System)
	for _, m := range req.Messages {
		for _, blk := range m.Content {
			b.WriteString("\n" + blk.Text + blk.ToolOutput)
		}
	}
	return b.String()
}

func findToolOutput(req *model.GenerateRequest, toolUseID string) (string, bool) {
	for _, m := range req.Messages {
		for _, blk := range m.Content {
			if blk.Type == model.BlockTypeToolResult && blk.ToolUseID == toolUseID {
				return blk.ToolOutput, true
			}
		}
	}
	return "", false
}

func waitSSERunFinished(t *testing.T, sse *e2eSSEStream, wantRunID string) core.RunEventData {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		frame, ok := sse.nextFrame(t, time.Until(deadline))
		if !ok {
			t.Fatalf("SSE closed before run.finished (run=%s)", wantRunID)
		}
		if ev := mustDecodeJSON[core.Event](t, []byte(frame.Data)); ev.Type == core.EventRunFinished {
			if d := mustDecodeJSON[core.RunEventData](t, ev.Data); wantRunID == "" || d.RunID == wantRunID {
				return d
			}
		}
	}
}

func TestSlice2DTwoTierCompactionAndBlobReadback(t *testing.T) {
	t.Parallel()

	const (
		userGoal     = "Run two-tier compaction and blob verification."
		tailKeepMark = "PHASE_LEN_2_TAIL_KEEP"
	)
	var (
		mu                                      sync.Mutex
		mainStep, missingStep                   int
		compactionReqs                          []*model.GenerateRequest
		step5Req                                *model.GenerateRequest
		inlineRef, extRef, wantSummary          string
		tier1Checked, tier2Checked, blobChecked bool
		runPhase                                atomic.Int32
	)

	prov := &dynamicE2EProvider{
		name: "replay-2d-tier12",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			if req.Metadata[model.MetadataKeyPurpose] == string(model.UsagePurposeCompaction) {
				compactionReqs = append(compactionReqs, req.Clone())
				inRef, exRef := inlineRef, extRef
				mu.Unlock()
				cText := flattenReqText(req)
				for _, want := range []string{
					"## 1. Current Goal & Active User Statements",
					"## 2. Active Constraints & Authorization Boundaries",
					"## 3. Confirmed Decisions & Key Environment State",
					"## 4. Completion Evidence & Key blob:// Pointers",
					"## 5. Failed Approaches",
					"## 6. Remaining Work & Next Steps",
					"Target summary budget: <= 800 tokens.",
					"<conversation>", userGoal, "HEADER_exact2k", "PHASE_LEN_1", inRef, exRef,
				} {
					if want == "" || !strings.Contains(cText, want) {
						return nil, fmt.Errorf("compaction prompt missing %q", want)
					}
				}
				if strings.Contains(cText, tailKeepMark) {
					return nil, fmt.Errorf("compaction prompt must not consume protected tail %q", tailKeepMark)
				}
				summary := fmt.Sprintf("## 1. Current Goal & Active User Statements\nVerify two-tier compaction.\n## 2. Active Constraints & Authorization Boundaries\nKeep exact identifiers.\n## 3. Confirmed Decisions & Key Environment State\nTier 1 masked 2049B and 64KiB outputs before Tier 2.\n## 4. Completion Evidence & Key blob:// Pointers\nInline: %s External: %s\n## 5. Failed Approaches\nNone.\n## 6. Remaining Work & Next Steps\nRead both blob:// targets.", inRef, exRef)
				mu.Lock()
				wantSummary = summary
				mu.Unlock()
				return emitTextTurn(summary, model.StopReasonStop, ctxUsage(4200, 180))
			}
			if runPhase.Load() == 2 {
				missingStep++
				step, exRef := missingStep, extRef
				mu.Unlock()
				if step == 1 {
					return emitToolTurn(ctxUsage(600, 40), ctxToolCall{"tu_missing_blob", "read", mustRawJSON(map[string]any{"path": exRef})})
				}
				return emitTextTurn("Blocker confirmed: blob_missing_locally.", model.StopReasonStop, ctxUsage(700, 30))
			}
			mainStep++
			step := mainStep
			mu.Unlock()

			switch step {
			case 1:
				return emitToolTurn(ctxUsage(1200, 80),
					ctxToolCall{"tu_exact2k", "e2e_payload", mustRawJSON(map[string]any{"tag": "exact2k", "bytes": ctxmod.DefaultMaskMinBytes})},
					ctxToolCall{"tu_over2k", "e2e_payload", mustRawJSON(map[string]any{"tag": "over2k", "bytes": ctxmod.DefaultMaskMinBytes + 1})},
					ctxToolCall{"tu_inline", "e2e_payload", mustRawJSON(map[string]any{"tag": "inline64k", "bytes": core.DefaultInlineActionResultBytes})},
				)
			case 2:
				return emitToolTurn(ctxUsage(17000, 80), ctxToolCall{"tu_ext", "e2e_payload", mustRawJSON(map[string]any{"tag": "ext64kplus", "bytes": core.DefaultInlineActionResultBytes + 1})})
			case 3:
				// Tier 1 masks >2048B outputs (tu_over2k, tu_inline) while preserving 2048B (tu_exact2k) and protected-tail tu_ext.
				exactOut, ok2k := findToolOutput(req, "tu_exact2k")
				overOut, okOver := findToolOutput(req, "tu_over2k")
				inlineOut, okI := findToolOutput(req, "tu_inline")
				extOut, okE := findToolOutput(req, "tu_ext")
				inRef := blobRefRe.FindString(inlineOut)
				if !ok2k || !okOver || !okI || !okE || inRef == "" ||
					!strings.Contains(exactOut, "HEADER_exact2k") || !strings.Contains(exactOut, "FOOTER_exact2k") || strings.Contains(exactOut, "[tool_result masked:") ||
					!strings.Contains(overOut, "[tool_result masked: tool=e2e_payload, status=ok, original_bytes=2049, ref=blob://act_") ||
					strings.Contains(overOut, "HEADER_over2k") || strings.Contains(overOut, "FOOTER_over2k") ||
					!strings.Contains(inlineOut, "[tool_result masked: tool=e2e_payload, status=ok, original_bytes=65536, ref=blob://act_") ||
					strings.Contains(inlineOut, "HEADER_inline64k") || strings.Contains(inlineOut, "FOOTER_inline64k") ||
					!strings.Contains(extOut, "HEADER_ext64kplus") || strings.Contains(extOut, "[tool_result masked:") || strings.Contains(flattenReqText(req), "ref=unavailable") {
					return nil, fmt.Errorf("tier 1 projection mismatch: ok=(%v,%v,%v,%v) over=%q inline=%q", ok2k, okOver, okI, okE, overOut, inlineOut)
				}
				mu.Lock()
				compCount := len(compactionReqs)
				inlineRef = inRef
				tier1Checked = compCount == 0
				mu.Unlock()
				if compCount != 0 {
					return nil, fmt.Errorf("expected zero compaction calls after tier 1, got %d", compCount)
				}
				// StopReasonLength injects #204 synthetic length_continue user message before Tier 2 runs on step 6.
				return emitTextTurn("PHASE_LEN_1\n"+strings.Repeat("alpha-narrative-segment-0123456789abcdef\n", 600), model.StopReasonLength, ctxUsage(18200, 1000))
			case 4:
				extOut, okE := findToolOutput(req, "tu_ext")
				exRef := blobRefRe.FindString(extOut)
				if !okE || exRef == "" || !strings.Contains(extOut, "[tool_result masked: tool=e2e_payload, status=ok, original_bytes=65537, ref=blob://act_") ||
					strings.Contains(extOut, "HEADER_ext64kplus") || strings.Contains(extOut, "FOOTER_ext64kplus") {
					return nil, fmt.Errorf("step 4 expected tu_ext masked: ok=%v out=%q", okE, extOut)
				}
				mu.Lock()
				compCount := len(compactionReqs)
				extRef = exRef
				mu.Unlock()
				if compCount != 0 {
					return nil, fmt.Errorf("expected zero compaction calls on step 4, got %d", compCount)
				}
				return emitTextTurn("PHASE_LEN_1B\n"+strings.Repeat("gamma-narrative-segment-0123456789abcdef\n", 600), model.StopReasonLength, ctxUsage(15000, 1000))
			case 5:
				return emitTextTurn(tailKeepMark+"\n"+strings.Repeat("beta-tail-segment-0123456789abcdef\n", 120), model.StopReasonLength, ctxUsage(19200, 1500))
			case 6:
				s5Text := flattenReqText(req)
				refs := blobRefRe.FindAllString(s5Text, -1)
				mu.Lock()
				compCount, summary := len(compactionReqs), wantSummary
				step5Req = req.Clone()
				tier2Checked = compCount == 1 && summary != "" && strings.Contains(s5Text, summary)
				mu.Unlock()
				if len(refs) < 2 {
					return nil, fmt.Errorf("step 5 missing visible blob:// pointers: %v", refs)
				}
				return emitToolTurn(ctxUsage(2500, 80),
					ctxToolCall{"tu_read_inline", "read", mustRawJSON(map[string]any{"path": refs[0], "offset": 1, "limit": 3})},
					ctxToolCall{"tu_read_ext", "read", mustRawJSON(map[string]any{"path": refs[1], "offset": 1, "limit": 3})},
				)
			default:
				inRes, okIn := findToolOutput(req, "tu_read_inline")
				exRes, okEx := findToolOutput(req, "tu_read_ext")
				wantIn := "HEADER_inline64k\nline_inline64k_0123456789abcdef0123456789abcdef\nline_inline64k_0123456789abcdef0123456789abcdef"
				wantEx := "HEADER_ext64kplus\nline_ext64kplus_0123456789abcdef0123456789abcdef\nline_ext64kplus_0123456789abcdef0123456789abcdef"
				_, inBody, hasInBody := strings.Cut(inRes, "\n---\n")
				_, exBody, hasExBody := strings.Cut(exRes, "\n---\n")
				mu.Lock()
				blobChecked = okIn && okEx && hasInBody && hasExBody &&
					strings.TrimSuffix(inBody, "\n") == wantIn && strings.TrimSuffix(exBody, "\n") == wantEx
				mu.Unlock()
				return emitTextTurn("tier1-tier2-blob-ok", model.StopReasonStop, ctxUsage(2800, 60))
			}
		},
	}

	verifyRealEriServeSlice2DRoutes(t)
	env := newCtxTelEnv(t, ctxTelEnvCfg{
		provider: prov, models: []model.ModelConfig{ctxModelCfg("ctx1", 24000, 2048)},
		hostOpts: cli.HostOptions{ContextConfig: ctxmod.Config{SafetyBuffer: 2000, Tier1ProtectedTailTokens: 2000, Tier2ProtectedTailTokens: 2200, SummarySoftBudgetTokens: 800}},
	})
	assertSlice2DCapabilities(t, env.api)

	sess, _ := env.createSession(t, map[string]any{"title": "TwoTierBlob", "active_model": "replay/ctx1", "thinking_level": "high"})
	runPhase.Store(1)
	run1 := env.mustSendOK(t, sess.ID, "k-2tier-1", userGoal)

	mu.Lock()
	gotT1, gotT2, gotBlob, compReqs, s5Req, inRef, exRef, summary := tier1Checked, tier2Checked, blobChecked, slices.Clone(compactionReqs), step5Req, inlineRef, extRef, wantSummary
	mu.Unlock()
	if !gotT1 || !gotT2 || !gotBlob || len(compReqs) != 1 || compReqs[0].ThinkingLevel != model.ThinkingLevelOff || s5Req == nil {
		t.Fatalf("pipeline flags: tier1=%v tier2=%v blob=%v compactions=%d", gotT1, gotT2, gotBlob, len(compReqs))
	}
	const wantCostUSD = 80100*2.0/1e6 + 3980*8.0/1e6
	if run1.UsageTotal.CallCount != 8 || run1.UsageTotal.Tokens.UncachedInputTokens != 80100 || run1.UsageTotal.Tokens.OutputTokens != 3980 ||
		run1.UsageTotal.Cost.Status != model.CostStatusExact || run1.UsageTotal.Cost.CostUSD == nil || math.Abs(*run1.UsageTotal.Cost.CostUSD-wantCostUSD) > 1e-9 {
		t.Fatalf("run1 usage_total mismatch: %+v (want cost=%.5f)", run1.UsageTotal, wantCostUSD)
	}
	rec, err := env.host.Context.LatestCompaction(context.Background(), sess.ID)
	if err != nil || rec == nil || rec.UpToSeq <= 0 || rec.SummaryText != summary {
		t.Fatalf("LatestCompaction = (%+v, %v)", rec, err)
	}
	if ms, err := env.host.Context.MaskState(context.Background(), sess.ID); err != nil || ms.MaskedUpToSeq <= 0 {
		t.Fatalf("MaskState = (%+v, %v)", ms, err)
	}

	storedMsgs, err := env.host.Store.ListMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	cText := flattenReqText(compReqs[0])
	var syntheticInCompacted bool
	for _, m := range storedMsgs {
		if m.Seq <= rec.UpToSeq && core.IsSyntheticMessage(m.Metadata) && strings.Contains(string(m.Metadata), `"length_continue"`) && len(m.Content) > 0 {
			syntheticInCompacted = true
			if strings.Contains(cText, m.Content[0].Text) {
				t.Fatalf("compaction prompt leaked synthetic length_continue text: %q", m.Content[0].Text)
			}
		}
	}
	if !syntheticInCompacted {
		t.Fatal("expected synthetic length_continue message inside compacted range")
	}
	s5Text := flattenReqText(s5Req)
	if !strings.Contains(s5Text, summary) || !strings.Contains(s5Text, tailKeepMark) ||
		strings.Contains(s5Text, "HEADER_exact2k") || strings.Contains(s5Text, "PHASE_LEN_1") {
		t.Fatal("step 5 prompt must include full summary + protected tail and evict pre-compaction messages")
	}
	rawStored := string(e2eJSONRaw(t, storedMsgs))
	if !strings.Contains(rawStored, "FOOTER_inline64k") || !strings.Contains(rawStored, "FOOTER_ext64kplus") || strings.Contains(rawStored, "[tool_result masked:") {
		t.Fatal("immutable messages table mutated across two-tier compaction")
	}

	acts, err := env.host.Store.ListActionsByRun(context.Background(), run1.ID)
	if err != nil {
		t.Fatal(err)
	}
	var extBlobFile, inActID, exActID string
	for _, a := range acts {
		switch a.ToolUseID {
		case "tu_inline":
			inActID = a.ID
			if a.BlobPath != "" || len(a.ResultContent) != core.DefaultInlineActionResultBytes {
				t.Fatalf("64KiB action should stay inline: blob_path=%q len=%d", a.BlobPath, len(a.ResultContent))
			}
		case "tu_ext":
			exActID = a.ID
			extBlobFile = filepath.Join(env.home, "blobs", a.BlobPath)
			if a.BlobPath == "" {
				t.Fatal("65537B action should externalize to <HomeDir>/blobs/")
			}
			if _, err := os.Stat(extBlobFile); err != nil {
				t.Fatalf("missing externalized blob %s: %v", extBlobFile, err)
			}
		}
	}
	if inRef != "blob://"+inActID || exRef != "blob://"+exActID {
		t.Fatalf("visible refs (%q, %q) != action IDs (%q, %q)", inRef, exRef, inActID, exActID)
	}
	if err := os.Remove(extBlobFile); err != nil {
		t.Fatal(err)
	}
	runPhase.Store(2)
	run2 := env.mustSendOK(t, sess.ID, "k-2tier-missing", "Read missing externalized blob.")
	rawActs2, _ := env.api.doJSON(t, http.MethodGet, "/api/runs/"+run2.ID+"/actions", nil, http.StatusOK)
	if acts2 := mustDecodeJSON[wsE2ERunActionsDTO](t, rawActs2); len(acts2.Actions) != 1 || !acts2.Actions[0].ResultIsError ||
		acts2.Actions[0].ResultMetadata["error_code"] != "blob_missing_locally" || !strings.Contains(acts2.Actions[0].ResultContent, "原文仅存于原执行设备") {
		t.Fatalf("missing blob action = %+v", acts2.Actions)
	}
}

func TestSlice2DManualCompactAndHandoff(t *testing.T) {
	t.Parallel()

	var (
		mu                    sync.Mutex
		compReqs, handoffReqs []*model.GenerateRequest
		preBlobID, postBlobID string
	)
	prov := &dynamicE2EProvider{
		name: "replay-2d-compact-handoff",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			switch req.Metadata[model.MetadataKeyPurpose] {
			case string(model.UsagePurposeCompaction):
				mu.Lock()
				compReqs = append(compReqs, req.Clone())
				mu.Unlock()
				return emitTextTurn("## 1. Current Goal & Active User Statements\nCompacted manual summary.", model.StopReasonStop, &model.Usage{UncachedInputTokens: 3200, OutputTokens: 110})
			case string(ctxmod.UsagePurposeHandoff):
				mu.Lock()
				handoffReqs = append(handoffReqs, req.Clone())
				mu.Unlock()
				return emitTextTurn("## 1. Current Goal & Active User Statements\nSelf-contained handoff brief.", model.StopReasonStop, &model.Usage{UncachedInputTokens: 1900, OutputTokens: 140})
			default:
				txt := flattenReqText(req)
				if strings.Contains(txt, "EMIT_PRE_HO_BLOB") && !strings.Contains(txt, "HEADER_preho") {
					return emitToolTurn(nil, ctxToolCall{"tu_pre_ho", "e2e_payload", mustRawJSON(map[string]any{"tag": "preho", "bytes": 3000})})
				}
				if strings.Contains(txt, "EMIT_POST_HO_BLOB") && !strings.Contains(txt, "HEADER_postho") {
					return emitToolTurn(nil, ctxToolCall{"tu_post_ho", "e2e_payload", mustRawJSON(map[string]any{"tag": "postho", "bytes": 3000})})
				}
				if strings.Contains(txt, "VERIFY_HO_BLOB_AUTH") {
					if _, done := findToolOutput(req, "tu_ho_read_pre"); !done {
						mu.Lock()
						preID, postID := preBlobID, postBlobID
						mu.Unlock()
						return emitToolTurn(nil,
							ctxToolCall{"tu_ho_read_pre", "read", mustRawJSON(map[string]any{"path": "blob://" + preID, "offset": 1, "limit": 2})},
							ctxToolCall{"tu_ho_read_post", "read", mustRawJSON(map[string]any{"path": "blob://" + postID, "offset": 1, "limit": 2})},
						)
					}
					return emitTextTurn("handoff-blob-auth-done", model.StopReasonStop, nil)
				}
				return emitTextTurn("assistant detail "+strings.Repeat("decision-record-0123456789abcdef\n", 90), model.StopReasonStop, nil)
			}
		},
	}

	env := newCtxTelEnv(t, ctxTelEnvCfg{provider: prov, models: []model.ModelConfig{ctxModelCfg("ctx1", 64000, 4096), ctxModelCfg("ctx2", 128000, 4096)}})
	rawProj, _ := env.api.doJSON(t, http.MethodPost, "/api/projects", map[string]any{"name": "Preview3Proj"}, http.StatusCreated)
	projID := mustDecodeJSON[struct {
		ID string `json:"id"`
	}](t, rawProj).ID

	srcSess, _ := env.createSession(t, map[string]any{"project_id": projID, "title": "ManualCompactSrc", "active_model": "replay/ctx1", "thinking_level": "high"})
	env.api.doJSON(t, http.MethodPut, "/api/sessions/"+srcSess.ID+"/workspace", map[string]any{"root_path": env.workDir}, http.StatusOK)

	if noop := env.compact(t, srcSess.ID, map[string]any{}); noop.Compacted || noop.Reason != ctxmod.ReasonNothingToCompact {
		t.Fatalf("empty compact = %+v", noop)
	}
	preRun := env.mustSendOK(t, srcSess.ID, "k-ch-0", "EMIT_PRE_HO_BLOB "+strings.Repeat("requirement-clause-0123456789abcdef\n", 90))
	for i := 1; i < 4; i++ {
		body := fmt.Sprintf("user turn %d %s", i+1, strings.Repeat("requirement-clause-0123456789abcdef\n", 90))
		if i == 3 {
			body = "final short user confirmation"
		}
		env.mustSendOK(t, srcSess.ID, fmt.Sprintf("k-ch-%d", i), body)
	}
	srcMsgsBefore := env.listMessages(t, srcSess.ID)
	wantUpToSeq := srcMsgsBefore[len(srcMsgsBefore)-1].Seq

	if comp := env.compact(t, srcSess.ID, map[string]any{"instructions": "preserve exact API endpoints"}); !comp.Compacted || comp.Compaction == nil || comp.Compaction.UpToSeq <= 0 ||
		comp.AfterTokens >= comp.BeforeTokens || comp.Usage == nil || comp.Cost == nil || comp.Cost.Status != model.CostStatusExact || len(env.listMessages(t, srcSess.ID)) != len(srcMsgsBefore) {
		t.Fatalf("manual compact = %+v", comp)
	}

	ho := env.handoff(t, srcSess.ID, map[string]any{
		"title": "Handoff Child", "active_model": "replay/ctx2", "thinking_level": "low", "instructions": "carry forward remaining work",
	})
	handoffUpToSeq, okUpTo := ho.Session.Metadata["handoff_up_to_seq"].(float64)
	if ho.Session.ID == "" || ho.Session.ProjectID != projID || ho.Session.ParentSessionID != srcSess.ID ||
		ho.Session.ForkedUpToSeq != 0 || ho.Session.ActiveModel != "replay/ctx2" || ho.Session.ThinkingLevel != model.ThinkingLevelLow ||
		ho.HandoffSummary == "" || ho.Usage == nil || ho.Cost == nil || ho.Cost.Status != model.CostStatusExact ||
		ho.Session.Metadata["handoff_parent_session_id"] != srcSess.ID || !okUpTo || handoffUpToSeq != float64(wantUpToSeq) {
		t.Fatalf("handoff response = %+v (want handoff_up_to_seq=%d)", ho, wantUpToSeq)
	}

	wsRaw, _ := env.api.doJSON(t, http.MethodGet, "/api/sessions/"+ho.Session.ID+"/workspace", nil, http.StatusOK)
	ws := mustDecodeJSON[struct {
		Bound     bool   `json:"bound"`
		Dedicated bool   `json:"dedicated"`
		RootPath  string `json:"root_path"`
	}](t, wsRaw)
	wantDir, _ := filepath.EvalSymlinks(env.workDir)
	gotDir, _ := filepath.EvalSymlinks(ws.RootPath)
	if !ws.Bound || !ws.Dedicated || gotDir != wantDir {
		t.Fatalf("handoff workspace = %+v, want %q", ws, wantDir)
	}

	if childMsgs := env.listMessages(t, ho.Session.ID); len(childMsgs) != 1 || childMsgs[0].Role != model.RoleUser ||
		len(childMsgs[0].Content) != 1 || childMsgs[0].Content[0].Text != ho.HandoffSummary ||
		childMsgs[0].Metadata["synthetic"] != true || childMsgs[0].Metadata["source"] != "handoff" ||
		childMsgs[0].Metadata["parent_session_id"] != srcSess.ID {
		t.Fatalf("handoff first message = %+v", childMsgs)
	}

	if defHO := env.handoff(t, srcSess.ID, map[string]any{}); defHO.Session.ActiveModel != "replay/ctx1" || defHO.Session.ThinkingLevel != model.ThinkingLevelHigh {
		t.Fatalf("default handoff inheritance = (%q, %q)", defHO.Session.ActiveModel, defHO.Session.ThinkingLevel)
	}

	postRun := env.mustSendOK(t, srcSess.ID, "k-ch-post-ho", "EMIT_POST_HO_BLOB")
	preActs, err := env.host.Store.ListActionsByRun(context.Background(), preRun.ID)
	postActs, postErr := env.host.Store.ListActionsByRun(context.Background(), postRun.ID)
	if err != nil || postErr != nil || len(preActs) != 1 || len(postActs) != 1 {
		t.Fatalf("handoff blob seed actions: pre=(%d,%v) post=(%d,%v)", len(preActs), err, len(postActs), postErr)
	}
	mu.Lock()
	preBlobID, postBlobID = preActs[0].ID, postActs[0].ID
	mu.Unlock()
	childRun := env.mustSendOK(t, ho.Session.ID, "k-ho-child-auth", "VERIFY_HO_BLOB_AUTH")
	rawChildActs, _ := env.api.doJSON(t, http.MethodGet, "/api/runs/"+childRun.ID+"/actions", nil, http.StatusOK)
	childActs := mustDecodeJSON[wsE2ERunActionsDTO](t, rawChildActs).Actions
	if len(childActs) != 2 {
		t.Fatalf("expected 2 handoff child blob read actions, got %d", len(childActs))
	}
	var preOK, postDenied bool
	for _, a := range childActs {
		switch a.ResolvedTarget {
		case "blob:" + preBlobID:
			preOK = !a.ResultIsError && strings.Contains(a.ResultContent, "HEADER_preho")
		case "blob:" + postBlobID:
			postDenied = a.ResultIsError && a.ResultMetadata["error_code"] == "not_found" && !strings.Contains(a.ResultContent, "HEADER_postho")
		}
	}
	if !preOK || !postDenied {
		t.Fatalf("handoff blob authorization mismatch: preOK=%v postDenied=%v acts=%+v", preOK, postDenied, childActs)
	}

	mu.Lock()
	cReqs, hReqs := slices.Clone(compReqs), slices.Clone(handoffReqs)
	mu.Unlock()
	if len(cReqs) != 1 || cReqs[0].ThinkingLevel != model.ThinkingLevelOff || !strings.Contains(flattenReqText(cReqs[0]), "preserve exact API endpoints") ||
		len(hReqs) != 2 || hReqs[0].ThinkingLevel != model.ThinkingLevelOff || hReqs[0].Model.Model != "ctx2" ||
		!strings.Contains(flattenReqText(hReqs[0]), "carry forward remaining work") || hReqs[1].ThinkingLevel != model.ThinkingLevelOff {
		t.Fatalf("unexpected compact/handoff requests: comp=%d handoff=%d", len(cReqs), len(hReqs))
	}
}

func TestSlice2DContextExhaustedCircuitBreaker(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, modelID string, win int, ctxCfg ctxmod.Config, seedN, seedRep int, triggerPrompt string, prov model.Provider, postCheck func(*ctxTelEnv, string, e2eRunDTO)) {
		t.Helper()
		env := newCtxTelEnv(t, ctxTelEnvCfg{
			provider: prov, models: []model.ModelConfig{ctxModelCfg(modelID, win, 512), ctxModelCfg("large", 128000, 4096)},
			hostOpts: cli.HostOptions{ContextConfig: ctxCfg},
		})
		sess, hdr := env.createSession(t, map[string]any{"title": "Exhaust-" + modelID, "active_model": "replay/" + modelID})
		env.seedTextTurns(t, sess.ID, seedN, seedRep)
		sse := env.openSessionSSE(t, hdr, sess.ID)

		failedRun := env.sendAndWait(t, sess.ID, "k-exh-fail", triggerPrompt)
		finEv := waitSSERunFinished(t, sse, failedRun.ID)
		if failedRun.Status != store.RunStatusFailed || finEv.ErrorCode != core.ErrorCodeContextExhausted || !strings.Contains(failedRun.ErrorMessage, core.ErrorCodeContextExhausted) {
			t.Fatalf("expected context_exhausted: run=%+v sse=%+v", failedRun, finEv)
		}
		if postCheck != nil {
			postCheck(env, sess.ID, failedRun)
		}
		rawGet, _ := env.api.doJSON(t, http.MethodGet, "/api/sessions/"+sess.ID, nil, http.StatusOK)
		cur := mustDecodeJSON[ctxTelSessionDTO](t, rawGet)
		if cur.Paused {
			t.Fatal("context_exhausted must not lock or pause the session")
		}
		env.api.doJSON(t, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{"version": cur.Version, "active_model": "replay/large"}, http.StatusOK)
		env.mustSendOK(t, sess.ID, "k-exh-recover", "continue on larger window")
	}

	t.Run("two_consecutive_no_gain", func(t *testing.T) {
		t.Parallel()
		var mainCalls, compCalls atomic.Int32
		prov := &dynamicE2EProvider{
			name: "replay-2d-exhaust-2fail",
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				if req.Metadata[model.MetadataKeyPurpose] == string(model.UsagePurposeCompaction) {
					compCalls.Add(1)
					return emitTextTurn("   ", model.StopReasonStop, ctxUsage(3000, 5))
				}
				if req.Model.Model == "large" {
					return emitTextTurn("recovered-on-large-window", model.StopReasonStop, ctxUsage(5000, 30))
				}
				if mainCalls.Add(1) == 1 {
					return emitToolTurn(ctxUsage(6600, 60), ctxToolCall{"tu_small_step", "e2e_payload", mustRawJSON(map[string]any{"tag": "tiny", "bytes": 120})})
				}
				return emitTextTurn("unreachable", model.StopReasonStop, nil)
			},
		}
		runCase(t, "small", 8000, ctxmod.Config{SafetyBuffer: 1000, Tier1ProtectedTailTokens: 400, Tier2ProtectedTailTokens: 200, SummarySoftBudgetTokens: 400},
			4, 130, "trigger two consecutive compaction failures", prov, func(_ *ctxTelEnv, _ string, _ e2eRunDTO) {
				if compCalls.Load() != 2 || mainCalls.Load() != 1 {
					t.Fatalf("compCalls=%d mainCalls=%d, want (2, 1)", compCalls.Load(), mainCalls.Load())
				}
			})
	})

	t.Run("post_compaction_exceeds_hard_limit", func(t *testing.T) {
		t.Parallel()
		var compCalls atomic.Int32
		prov := &dynamicE2EProvider{
			name: "replay-2d-exhaust-hard",
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				if req.Metadata[model.MetadataKeyPurpose] == string(model.UsagePurposeCompaction) {
					compCalls.Add(1)
					return emitTextTurn("## 1. Goal\nTiny summary.", model.StopReasonStop, ctxUsage(2000, 20))
				}
				return emitTextTurn("recovered-after-hard-limit", model.StopReasonStop, ctxUsage(4000, 20))
			},
		}
		runCase(t, "tiny", 6000, ctxmod.Config{SafetyBuffer: 600, Tier1ProtectedTailTokens: 200, Tier2ProtectedTailTokens: 200, SummarySoftBudgetTokens: 300},
			2, 180, "HUGE_TAIL "+strings.Repeat("uncompactable-latest-turn-0123456789abcdef\n", 450), prov, func(env *ctxTelEnv, sessID string, failedRun e2eRunDTO) {
				if compCalls.Load() != 1 || !strings.Contains(failedRun.ErrorMessage, "compacted context still exceeds hard model input limit") {
					t.Fatalf("hard-limit branch mismatch: compCalls=%d err=%q", compCalls.Load(), failedRun.ErrorMessage)
				}
				if rec, err := env.host.Context.LatestCompaction(context.Background(), sessID); err != nil || rec == nil || rec.UpToSeq <= 0 {
					t.Fatalf("expected persisted compaction before hard-limit abort: (%+v, %v)", rec, err)
				}
			})
	})
}

func TestSlice2DCrossCompactionThreePointFork(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		compactCount   int
		observedBySess = make(map[string][]*model.GenerateRequest)
	)
	prov := &dynamicE2EProvider{
		name: "replay-2d-fork",
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			if req.Metadata[model.MetadataKeyPurpose] == string(model.UsagePurposeCompaction) {
				mu.Lock()
				compactCount++
				n := compactCount
				mu.Unlock()
				return emitTextTurn(fmt.Sprintf("## 1. Current Goal & Active User Statements\nSUMMARY_C%d_MARKER", n), model.StopReasonStop, &model.Usage{UncachedInputTokens: 2000, OutputTokens: 80})
			}
			sid := req.Metadata[model.MetadataKeySessionID]
			mu.Lock()
			observedBySess[sid] = append(observedBySess[sid], req.Clone())
			mu.Unlock()
			if txt := flattenReqText(req); strings.Contains(txt, "CALL_TOOL_NOW") && !strings.Contains(txt, "HEADER_forktool") && !strings.Contains(txt, "[tool_result masked:") {
				return emitToolTurn(nil, ctxToolCall{"tu_fork_pair", "e2e_payload", mustRawJSON(map[string]any{"tag": "forktool", "bytes": 4096})})
			}
			return emitTextTurn("fork-turn-ack", model.StopReasonStop, nil)
		},
	}

	env := newCtxTelEnv(t, ctxTelEnvCfg{
		provider: prov, models: []model.ModelConfig{ctxModelCfg("ctx1", 64000, 4096)},
		hostOpts: cli.HostOptions{ContextConfig: ctxmod.Config{Tier2ProtectedTailTokens: 200}},
	})
	src, _ := env.createSession(t, map[string]any{"title": "ForkSource", "active_model": "replay/ctx1"})

	env.mustSendOK(t, src.ID, "k-f-p1a", "PHASE1_SECRET "+strings.Repeat("p1a-context-0123456789abcdef\n", 100))
	env.mustSendOK(t, src.ID, "k-f-tool", "CALL_TOOL_NOW "+strings.Repeat("p1-tool-0123456789abcdef\n", 100))
	var splitSeq int64
	for _, m := range env.listMessages(t, src.ID) {
		if m.Role == model.RoleAssistant && len(m.Content) > 0 && m.Content[0].Type == model.BlockTypeToolUse {
			splitSeq = m.Seq
			break
		}
	}
	env.api.doJSON(t, http.MethodPost, "/api/sessions/"+src.ID+"/fork", map[string]any{"up_to_seq": splitSeq}, http.StatusConflict)

	ctx := context.Background()
	env.mustSendOK(t, src.ID, "k-f-p1b", "phase1-after-tool "+strings.Repeat("p1b-detail-0123456789abcdef\n", 100))
	env.mustSendOK(t, src.ID, "k-f-p1c", "phase1-short")
	snapBeforeC1, err := env.host.Store.ListMessages(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	c1 := env.compact(t, src.ID, map[string]any{})
	if !c1.Compacted || c1.Compaction == nil {
		t.Fatalf("C1 compact failed: %+v", c1)
	}
	c1Seq := c1.Compaction.UpToSeq

	env.mustSendOK(t, src.ID, "k-f-p2a", "PHASE2_SECRET "+strings.Repeat("p2-context-0123456789abcdef\n", 120))
	env.mustSendOK(t, src.ID, "k-f-p2b", "phase2-tail "+strings.Repeat("p2b-detail-0123456789abcdef\n", 180))
	env.mustSendOK(t, src.ID, "k-f-p2c", "phase2-short")
	snapBeforeC2, err := env.host.Store.ListMessages(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapBeforeC2) < len(snapBeforeC1) || !bytes.Equal(e2eJSONRaw(t, snapBeforeC1), e2eJSONRaw(t, snapBeforeC2[:len(snapBeforeC1)])) {
		t.Fatal("source messages mutated during C1 compaction")
	}
	c2 := env.compact(t, src.ID, map[string]any{})
	if !c2.Compacted || c2.Compaction == nil || c2.Compaction.UpToSeq <= c1Seq {
		t.Fatalf("C2 compact failed: %+v (c1Seq=%d)", c2, c1Seq)
	}
	c2Seq := c2.Compaction.UpToSeq

	env.mustSendOK(t, src.ID, "k-f-p3", "PHASE3_SECRET post-c2 context")
	if _, err := env.host.Context.AdvanceMaskWatermark(ctx, src.ID, c2Seq); err != nil {
		t.Fatalf("AdvanceMaskWatermark: %v", err)
	}

	origBefore, err := env.host.Store.ListMessages(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(origBefore) < len(snapBeforeC2) || !bytes.Equal(e2eJSONRaw(t, snapBeforeC2), e2eJSONRaw(t, origBefore[:len(snapBeforeC2)])) {
		t.Fatal("source messages mutated during C2 compaction")
	}
	var beforeSeq, betweenSeq int64
	afterSeq := origBefore[len(origBefore)-1].Seq
	for i, m := range origBefore {
		if m.Role == model.RoleAssistant && len(m.Content) > 0 && m.Content[0].Type == model.BlockTypeText {
			if beforeSeq == 0 && m.Seq > splitSeq && m.Seq < c1Seq {
				beforeSeq = m.Seq
			}
			if i > 0 && len(origBefore[i-1].Content) > 0 && strings.Contains(origBefore[i-1].Content[0].Text, "PHASE2_SECRET") && m.Seq > c1Seq && m.Seq < c2Seq {
				betweenSeq = m.Seq
			}
		}
	}
	if beforeSeq == 0 || betweenSeq == 0 || afterSeq <= c2Seq {
		t.Fatalf("invalid fork boundaries: before=%d c1=%d between=%d c2=%d after=%d", beforeSeq, c1Seq, betweenSeq, c2Seq, afterSeq)
	}

	for _, tc := range []struct {
		name                    string
		upToSeq, wantMask       int64
		wantCompSeqs            []int64
		wantCompSummaries       []string
		wantPresent, wantAbsent []string
	}{
		{"before_C1", beforeSeq, beforeSeq, nil, nil, []string{"PHASE1_SECRET", "[tool_result masked: tool=e2e_payload"}, []string{"HEADER_forktool", "phase1-after-tool", "SUMMARY_C1_MARKER", "SUMMARY_C2_MARKER", "PHASE2_SECRET", "PHASE3_SECRET"}},
		{"between_C1_and_C2", betweenSeq, betweenSeq, []int64{c1Seq}, []string{c1.Compaction.SummaryText}, []string{"SUMMARY_C1_MARKER", "PHASE2_SECRET"}, []string{"phase2-tail", "SUMMARY_C2_MARKER", "PHASE3_SECRET"}},
		{"after_C2", afterSeq, c2Seq, []int64{c1Seq, c2Seq}, []string{c1.Compaction.SummaryText, c2.Compaction.SummaryText}, []string{"SUMMARY_C2_MARKER", "PHASE3_SECRET"}, []string{"SUMMARY_C1_MARKER", "PHASE1_SECRET", "PHASE2_SECRET"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawFork, _ := env.api.doJSON(t, http.MethodPost, "/api/sessions/"+src.ID+"/fork", map[string]any{"up_to_seq": tc.upToSeq, "title": "fork-" + tc.name}, http.StatusCreated)
			child := mustDecodeJSON[ctxTelSessionDTO](t, rawFork)
			if child.ParentSessionID != src.ID || child.ForkedUpToSeq != tc.upToSeq {
				t.Fatalf("child = %+v", child)
			}
			childMsgs, err := env.host.Store.ListMessages(ctx, child.ID)
			if err != nil {
				t.Fatal(err)
			}
			var wantMsgs []store.StoredMessage
			for _, m := range origBefore {
				if m.Seq <= tc.upToSeq {
					wantMsgs = append(wantMsgs, m)
				}
			}
			if len(childMsgs) != len(wantMsgs) {
				t.Fatalf("child %s copied %d messages, want %d", tc.name, len(childMsgs), len(wantMsgs))
			}
			for i := range wantMsgs {
				if childMsgs[i].Seq != wantMsgs[i].Seq || childMsgs[i].Role != wantMsgs[i].Role || !bytes.Equal(e2eJSONRaw(t, childMsgs[i].Content), e2eJSONRaw(t, wantMsgs[i].Content)) {
					t.Fatalf("child %s msg[%d] mismatch: seq=(%d,%d) role=(%s,%s)", tc.name, i, childMsgs[i].Seq, wantMsgs[i].Seq, childMsgs[i].Role, wantMsgs[i].Role)
				}
			}
			comps, err := env.host.Context.ListCompactions(ctx, child.ID)
			if err != nil || len(comps) != len(tc.wantCompSeqs) {
				t.Fatalf("child compactions = (%d, %v), want %d", len(comps), err, len(tc.wantCompSeqs))
			}
			for i, wantSeq := range tc.wantCompSeqs {
				if comps[i].UpToSeq != wantSeq || comps[i].SummaryText != tc.wantCompSummaries[i] {
					t.Fatalf("child %s compaction[%d] = (seq=%d, %q), want (seq=%d, %q)", tc.name, i, comps[i].UpToSeq, comps[i].SummaryText, wantSeq, tc.wantCompSummaries[i])
				}
			}
			if ms, err := env.host.Context.MaskState(ctx, child.ID); err != nil || ms.MaskedUpToSeq != tc.wantMask {
				t.Fatalf("child mask watermark = (%d, %v), want %d", ms.MaskedUpToSeq, err, tc.wantMask)
			}
			env.mustSendOK(t, child.ID, "k-run-"+tc.name, "probe "+tc.name)
			mu.Lock()
			reqs := slices.Clone(observedBySess[child.ID])
			mu.Unlock()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 model request for child %s, got %d", child.ID, len(reqs))
			}
			text := flattenReqText(reqs[0])
			for _, w := range tc.wantPresent {
				if !strings.Contains(text, w) {
					t.Errorf("child %s prompt missing %q", tc.name, w)
				}
			}
			for _, f := range tc.wantAbsent {
				if strings.Contains(text, f) {
					t.Errorf("child %s prompt leaked %q", tc.name, f)
				}
			}
		})
	}

	origAfter, err := env.host.Store.ListMessages(ctx, src.ID)
	if err != nil || !bytes.Equal(e2eJSONRaw(t, origBefore), e2eJSONRaw(t, origAfter)) {
		t.Fatalf("source messages mutated across compactions/forks: err=%v", err)
	}
}

func TestSlice2DTelemetryWireCaptureDedupRedactionAndToggle(t *testing.T) {
	t.Parallel()

	const (
		// Opaque non-pattern credential forces runtime AuthStore secret forwarding rather than built-in regex redaction.
		apiSecret  = "eri-opaque-runtime-auth-9988776655443322"
		bodySecret = "sk-e2e-body-token-1122334455667788"
	)

	var (
		mu             sync.Mutex
		upstreamBodies [][]byte
		upstreamAuths  []string
		turnNo         int
	)
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/chat/completions" || err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		upstreamBodies, upstreamAuths = append(upstreamBodies, bytes.Clone(rawBody)), append(upstreamAuths, r.Header.Get("Authorization"))
		turnNo++
		n := turnNo
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for _, payload := range []map[string]any{
			{"id": "cmpl-tel", "object": "chat.completion.chunk", "model": "o1", "choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": fmt.Sprintf("reply-turn-%d", n)}}}},
			{"id": "cmpl-tel", "object": "chat.completion.chunk", "model": "o1", "choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
			{"id": "cmpl-tel", "object": "chat.completion.chunk", "model": "o1", "choices": []any{}, "usage": map[string]any{"prompt_tokens": 500 * n, "completion_tokens": 30}},
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", mustRawJSON(payload))
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(mockUpstream.Close)

	env := newCtxTelEnv(t, ctxTelEnvCfg{
		defaultRef: "mock-openai/o1",
		coreOpts:   []core.Option{core.WithStreamClientConfig(model.StreamClientConfig{HTTPClient: &http.Client{Transport: newDirectE2ETransport()}})},
	})
	if err := env.host.Runtime.Models().UpsertProvider("mock-openai", model.ProviderConfig{
		Name: "MockOpenAI", WireAPI: model.WireAPIOpenAICompletions, BaseURL: mockUpstream.URL + "/v1", Models: []model.ModelConfig{ctxModelCfg("o1", 64000, 4096)},
	}); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	env.api.doJSON(t, http.MethodPut, "/api/auth/mock-openai", map[string]any{"type": "bearer", "token": apiSecret}, http.StatusOK)
	assertAuthFilePerm0600(t, env.home)

	assertTelemetryCaptureSetting(t, env.api, http.MethodGet, nil, true)

	sess, _ := env.createSession(t, map[string]any{"title": "TelemetryE2E", "active_model": "mock-openai/o1"})
	env.mustSendOK(t, sess.ID, "k-tel-1", "Turn 1 secret check: "+bodySecret+" and "+apiSecret)
	env.mustSendOK(t, sess.ID, "k-tel-2", "Turn 2 reusing layer1 and turn 1")
	env.handoff(t, sess.ID, map[string]any{"title": "TelemetryHandoff", "instructions": "handoff check " + bodySecret})

	ctx := context.Background()
	calls, err := env.host.Telemetry.ListWireCalls(ctx, telemetry.ListWireCallsFilter{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("ListWireCalls: %v", err)
	}
	mu.Lock()
	rawBodies, rawAuths := slices.Clone(upstreamBodies), slices.Clone(upstreamAuths)
	mu.Unlock()
	if len(rawBodies) != 3 || len(rawAuths) != 3 || len(calls) != 3 {
		t.Fatalf("expected 3 upstream/telemetry calls, got upstream=%d auths=%d calls=%d", len(rawBodies), len(rawAuths), len(calls))
	}
	if rawAuths[0] != "Bearer "+apiSecret || rawAuths[1] != "Bearer "+apiSecret || rawAuths[2] != "Bearer "+apiSecret ||
		calls[0].Purpose != string(model.UsagePurposeMain) || calls[1].Purpose != string(model.UsagePurposeMain) || calls[2].Purpose != string(ctxmod.UsagePurposeHandoff) {
		t.Fatalf("auths=%v purposes=(%q,%q,%q)", rawAuths, calls[0].Purpose, calls[1].Purpose, calls[2].Purpose)
	}

	for i, call := range calls {
		rec, err := env.host.Telemetry.ReconstructWireCall(ctx, call.ID)
		if err != nil {
			t.Fatalf("ReconstructWireCall[%d]: %v", i, err)
		}
		wantBody := expectedRedactedWireBody(rawBodies[i], apiSecret, bodySecret)
		gotAuth := rec.Headers.Get("Authorization")
		if !bytes.Equal(rec.Body, wantBody) || gotAuth == "" || strings.Contains(gotAuth, apiSecret) || !strings.Contains(gotAuth, telemetry.RedactedValue) ||
			strings.Contains(string(rec.Body), apiSecret) || strings.Contains(string(rec.Body), bodySecret) {
			t.Fatalf("wire call[%d] reconstruction/redaction mismatch (auth=%q got=%d want=%d)", i, gotAuth, len(rec.Body), len(wantBody))
		}
	}
	if calls[1].DedupReusedBlocks <= 0 || calls[1].DedupReusedBytes <= 0 {
		t.Fatalf("call[1] expected chunk reuse: %+v", calls[1])
	}
	statsBeforeOff, err := env.host.Telemetry.StorageStats(ctx)
	if err != nil || statsBeforeOff.TotalCalls != 3 || statsBeforeOff.TotalReusedBlocks <= 0 || statsBeforeOff.UniqueChunks >= statsBeforeOff.TotalManifestBlocks {
		t.Fatalf("StorageStats = (%+v, %v)", statsBeforeOff, err)
	}

	for _, secret := range []string{apiSecret, bodySecret} {
		pat := "%" + secret + "%"
		var cnt int
		err := env.host.Store.WithReadTx(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx,
				`SELECT
				 (SELECT COUNT(1) FROM telemetry_wire_calls WHERE headers_json LIKE ? OR url LIKE ? OR metadata_json LIKE ? OR redaction_notes_json LIKE ? OR request_diff_json LIKE ? OR CAST(body_suffix AS TEXT) LIKE ?) +
				 (SELECT COUNT(1) FROM telemetry_content_chunks WHERE CAST(body AS TEXT) LIKE ?) +
				 (SELECT COUNT(1) FROM telemetry_manifest_blocks WHERE CAST(prefix_bytes AS TEXT) LIKE ? OR label LIKE ?)`,
				pat, pat, pat, pat, pat, pat, pat, pat, pat,
			).Scan(&cnt)
		})
		if err != nil || cnt != 0 {
			t.Fatalf("telemetry SQLite leaked secret %q: count=%d err=%v", secret, cnt, err)
		}
	}

	assertTelemetryCaptureSetting(t, env.api, http.MethodPatch, map[string]any{"detail_capture_enabled": false}, false)
	assertTelemetryCaptureSetting(t, env.api, http.MethodGet, nil, false)
	const turn3Text = "Turn 3 while capture is disabled"
	env.mustSendOK(t, sess.ID, "k-tel-3", turn3Text)

	mu.Lock()
	finalBodies, finalAuths := slices.Clone(upstreamBodies), slices.Clone(upstreamAuths)
	mu.Unlock()
	callsAfterOff, err := env.host.Telemetry.ListWireCalls(ctx, telemetry.ListWireCallsFilter{SessionID: sess.ID})
	statsAfterOff, statsErr := env.host.Telemetry.StorageStats(ctx)
	if err != nil || statsErr != nil || len(finalBodies) != 4 || len(finalAuths) != 4 || len(callsAfterOff) != 3 ||
		finalAuths[3] != "Bearer "+apiSecret || !bytes.Contains(finalBodies[3], []byte(turn3Text)) ||
		statsAfterOff.TotalCalls != statsBeforeOff.TotalCalls ||
		statsAfterOff.UniqueChunks != statsBeforeOff.UniqueChunks ||
		statsAfterOff.TotalManifestBlocks != statsBeforeOff.TotalManifestBlocks {
		t.Fatalf("after capture disabled: upstream=%d calls=%d stats=(%+v vs %+v) err=(%v,%v)",
			len(finalBodies), len(callsAfterOff), statsAfterOff, statsBeforeOff, err, statsErr)
	}
	if _, err := env.host.Telemetry.ReconstructWireCall(ctx, callsAfterOff[0].ID); err != nil {
		t.Fatalf("existing snapshot should remain readable: %v", err)
	}
	msgs := env.listMessages(t, sess.ID)
	if len(msgs) != 6 || len(msgs[5].Content) == 0 || msgs[5].Content[0].Text != "reply-turn-4" {
		t.Fatalf("turn 3 conversation affected by capture toggle: len=%d msgs=%+v", len(msgs), msgs)
	}
}
