//go:build eval_agent

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

type evalServer struct {
	baseURL, homeDir, logPath string
	secrets                   []string
	client                    *http.Client
	cmd                       *exec.Cmd
	logFile                   *os.File
	doneCh                    chan struct{}
	exitErr                   atomic.Pointer[error]
	stopOnce                  sync.Once
}

func startEvalServer(ctx context.Context, env caseEnv, extraEnv []string) (*evalServer, error) {
	args := []string{"serve", "--home", env.HomeDir, "--addr", "127.0.0.1:0"}
	if env.MaxSteps > 0 {
		args = append(args, "--max-steps", strconv.Itoa(env.MaxSteps))
	}
	if env.ServerMaxBudgetUSD > 0 {
		args = append(args, "--max-budget", strconv.FormatFloat(env.ServerMaxBudgetUSD, 'f', 6, 64))
	}
	logPath := filepath.Join(filepath.Dir(env.HomeDir), "serve.log")
	//nolint:gosec // Writing subprocess logs inside isolated temp trial directory.
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // Black-box eval runner intentionally launches compiled eri binary.
	cmd := exec.Command(env.BinPath, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = env.WorkDir, harness.CleanEnv(env.UserHomeDir, extraEnv...), 500*time.Millisecond
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start eri serve: %w", err)
	}
	s := &evalServer{
		homeDir: env.HomeDir, logPath: logPath, logFile: logFile, secrets: env.Secrets,
		cmd: cmd, doneCh: make(chan struct{}),
		// No client-wide timeout so synchronous endpoints like POST /compact obey per-call ctx (trialCtx).
		client: &http.Client{Transport: &http.Transport{Proxy: nil}},
	}
	go func() {
		if wErr := cmd.Wait(); wErr != nil {
			s.exitErr.Store(&wErr)
		}
		close(s.doneCh)
	}()
	var ep struct {
		PID  int    `json:"pid"`
		Addr string `json:"addr"`
	}
	if err := pollUntil(ctx, 15*time.Second, 30*time.Millisecond, func() (bool, error) {
		select {
		case <-s.doneCh:
			if p := s.exitErr.Load(); p != nil {
				return false, fmt.Errorf("eri serve exited early: %w", *p)
			}
			return false, errors.New("eri serve exited early")
		default:
		}
		if s.baseURL == "" {
			//nolint:gosec // Reading isolated temp --home server.json.
			if raw, rErr := os.ReadFile(filepath.Join(s.homeDir, "server.json")); rErr == nil && json.Unmarshal(raw, &ep) == nil && ep.PID == cmd.Process.Pid && strings.TrimSpace(ep.Addr) != "" {
				s.baseURL = "http://" + strings.TrimSpace(ep.Addr)
			}
			return false, nil
		}
		probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
		var h struct{ Status string }
		err := s.httpJSON(probeCtx, http.MethodGet, "/healthz", http.StatusOK, nil, &h)
		probeCancel()
		return err == nil && h.Status == "ok", nil
	}); err != nil {
		s.stop()
		return nil, err
	}
	return s, nil
}

func pollUntil(ctx context.Context, timeout, interval time.Duration, fn func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ok, err := fn(); err != nil || ok {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timeout after %s", timeout)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *evalServer) stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.cmd != nil && s.cmd.Process != nil {
			if s.cmd.Process.Signal(os.Interrupt) != nil {
				_ = s.cmd.Process.Kill()
			}
			select {
			case <-s.doneCh:
			case <-time.After(5 * time.Second):
				_ = s.cmd.Process.Kill()
				<-s.doneCh
			}
		}
		if s.logFile != nil {
			_ = s.logFile.Close()
		}
		s.client.CloseIdleConnections()
	})
}

func (s *evalServer) readLogs() (string, error) {
	//nolint:gosec // Reading isolated temp trial server log file.
	raw, err := os.ReadFile(s.logPath)
	if err != nil {
		return "", fmt.Errorf("read eri serve logs: %w", err)
	}
	return string(raw), nil
}

func (s *evalServer) httpJSON(ctx context.Context, method, path string, wantStatus int, reqBody, dst any) error {
	_, _, err := s.httpJSONRaw(ctx, method, path, wantStatus, reqBody, dst)
	return err
}

func (s *evalServer) httpJSONRaw(ctx context.Context, method, path string, wantStatus int, reqBody, dst any) (int, []byte, error) {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+path, body)
	if err != nil {
		return 0, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if wantStatus > 0 && resp.StatusCode != wantStatus {
		return resp.StatusCode, rawResp, fmt.Errorf("%s %s status=%d body=%s", method, path, resp.StatusCode, redactAndTrim(string(rawResp), s.secrets, 160))
	}
	if dst != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, dst); err != nil {
			return resp.StatusCode, rawResp, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, rawResp, nil
}

type apiRunDTO struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	CurrentStep  int    `json:"current_step"`
	StopReason   string `json:"stop_reason"`
	ErrorMessage string `json:"error_message"`
	UsageTotal   struct {
		Tokens struct {
			UncachedInputTokens int64 `json:"uncached_input_tokens"`
			CacheReadTokens     int64 `json:"cache_read_tokens"`
			CacheWriteTokens    int64 `json:"cache_write_tokens"`
			OutputTokens        int64 `json:"output_tokens"`
			ReasoningTokens     int64 `json:"reasoning_tokens"`
		} `json:"tokens"`
		Cost struct {
			CostUSD *float64 `json:"cost_usd"`
			Status  string   `json:"status"`
		} `json:"cost"`
		KnownCostUSD         float64  `json:"known_cost_usd"`
		UnknownCostCount     int      `json:"unknown_cost_count"`
		MainCacheReadTokens  int64    `json:"main_cache_read_tokens"`
		MainCacheInputTokens int64    `json:"main_cache_input_tokens"`
		MainCacheHitRate     *float64 `json:"main_cache_hit_rate"`
		CallCount            int      `json:"call_count"`
	} `json:"usage_total"`
}

func isTerminalRunStatus(st string) bool {
	return st == "completed" || st == "failed" || st == "aborted"
}

type apiActionDTO struct {
	ID             string            `json:"id"`
	StepNo         int               `json:"step_no"`
	ActionIndex    int               `json:"action_index"`
	ToolName       string            `json:"tool_name"`
	ResolvedTarget string            `json:"resolved_target"`
	SideEffect     bool              `json:"side_effect"`
	State          string            `json:"state"`
	ResultIsError  bool              `json:"result_is_error"`
	ResultSummary  string            `json:"result_summary"`
	ErrorMessage   string            `json:"error_message"`
	ResultContent  string            `json:"result_content"`
	ResultMetadata map[string]string `json:"result_metadata"`
	BlobPath       string            `json:"blob_path"`
	ArgsJSON       json.RawMessage   `json:"args_json"`
}

type apiMessageDTO struct {
	ID            string         `json:"id"`
	Seq           int64          `json:"seq"`
	RunID         string         `json:"run_id"`
	StepNo        int            `json:"step_no"`
	Role          string         `json:"role"`
	ThinkingLevel string         `json:"thinking_level"`
	StopReason    string         `json:"stop_reason"`
	Metadata      map[string]any `json:"metadata"`
	Content       []struct {
		Type       string          `json:"type"`
		Text       string          `json:"text"`
		ToolUseID  string          `json:"tool_use_id"`
		ToolName   string          `json:"tool_name"`
		ToolInput  json.RawMessage `json:"tool_input"`
		ToolOutput string          `json:"tool_output"`
	} `json:"content"`
	Raw json.RawMessage `json:"-"`
}

func (m *apiMessageDTO) UnmarshalJSON(data []byte) error {
	type alias apiMessageDTO
	var dec alias
	if err := json.Unmarshal(data, &dec); err != nil {
		return err
	}
	*m = apiMessageDTO(dec)
	m.Raw = bytes.Clone(data)
	return nil
}

func (s *evalServer) sendAndWait(ctx context.Context, sessID, text string) (apiRunDTO, []apiActionDTO, error) {
	var sent struct {
		EventID string `json:"event_id"`
		RunID   string `json:"run_id"`
	}
	if err := s.httpJSON(ctx, http.MethodPost, "/api/sessions/"+sessID+"/messages", http.StatusAccepted, map[string]any{"text": text}, &sent); err != nil {
		return apiRunDTO{}, nil, err
	}
	runID := sent.RunID
	if runID == "" {
		if err := pollUntil(ctx, 10*time.Minute, 25*time.Millisecond, func() (bool, error) {
			var ev struct {
				RunID string `json:"run_id"`
			}
			err := s.httpJSON(ctx, http.MethodGet, "/api/inbox/"+sent.EventID, http.StatusOK, nil, &ev)
			runID = ev.RunID
			return runID != "", err
		}); err != nil {
			return apiRunDTO{}, nil, err
		}
	}
	var run apiRunDTO
	if err := pollUntil(ctx, 10*time.Minute, 40*time.Millisecond, func() (bool, error) {
		err := s.httpJSON(ctx, http.MethodGet, "/api/runs/"+runID, http.StatusOK, nil, &run)
		return isTerminalRunStatus(run.Status), err
	}); err != nil {
		// Bounded abort + terminal convergence so in-flight timed-out requests never report exact $0 (#5 §3.2 #6).
		abortCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.httpJSON(abortCtx, http.MethodPost, "/api/runs/"+runID+"/abort", 0, map[string]any{}, nil)
		_ = pollUntil(abortCtx, 4*time.Second, 50*time.Millisecond, func() (bool, error) {
			var latest apiRunDTO
			if gErr := s.httpJSON(abortCtx, http.MethodGet, "/api/runs/"+runID, http.StatusOK, nil, &latest); gErr != nil {
				return false, nil
			}
			run = latest
			return isTerminalRunStatus(run.Status), nil
		})
		if run.ID == "" {
			run.ID = runID
		}
		var actResp struct{ Actions []apiActionDTO }
		_ = s.httpJSON(abortCtx, http.MethodGet, "/api/runs/"+run.ID+"/actions", http.StatusOK, nil, &actResp)
		if !isTerminalRunStatus(run.Status) || run.Status == "aborted" || run.UsageTotal.CallCount == 0 {
			// An aborted or timed-out in-flight model call may have been billed upstream without usage settlement.
			if run.UsageTotal.Cost.CostUSD != nil && run.UsageTotal.KnownCostUSD == 0 {
				run.UsageTotal.KnownCostUSD = *run.UsageTotal.Cost.CostUSD
			}
			run.UsageTotal.Cost.Status = "unknown"
			run.UsageTotal.Cost.CostUSD = nil
		}
		return run, actResp.Actions, err
	}
	var actResp struct{ Actions []apiActionDTO }
	return run, actResp.Actions, s.httpJSON(ctx, http.MethodGet, "/api/runs/"+run.ID+"/actions", http.StatusOK, nil, &actResp)
}

func (s *evalServer) listMessages(ctx context.Context, sessID string) ([]apiMessageDTO, error) {
	var all []apiMessageDTO
	for marker := ""; ; {
		p := "/api/sessions/" + sessID + "/messages?limit=200"
		if marker != "" {
			p += "&marker=" + marker
		}
		var page struct {
			Items      []apiMessageDTO `json:"items"`
			NextMarker string          `json:"next_marker"`
			HasMore    bool            `json:"has_more"`
		}
		if err := s.httpJSON(ctx, http.MethodGet, p, http.StatusOK, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if !page.HasMore || page.NextMarker == "" {
			return all, nil
		}
		marker = page.NextMarker
	}
}

func lastAssistantText(msgs []apiMessageDTO) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "assistant" {
			continue
		}
		var parts []string
		for _, c := range msgs[i].Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				parts = append(parts, c.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func verifyHomeSecretsAndPerms(homeDir, logs string, secrets []string, requireStateDB bool) error {
	return harness.VerifyNoSecretLeak(secrets, homeDir, logs, requireStateDB)
}
