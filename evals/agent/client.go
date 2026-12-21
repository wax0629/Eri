//go:build eval_agent

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wax0629/eri/evals/harness"
)

type evalServer struct {
	baseURL, homeDir, logPath string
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
	if env.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget", strconv.FormatFloat(env.MaxBudgetUSD, 'f', 6, 64))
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
	s := &evalServer{homeDir: env.HomeDir, logPath: logPath, logFile: logFile, cmd: cmd, doneCh: make(chan struct{}), client: &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}}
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
		var h struct{ Status string }
		return s.httpJSON(ctx, http.MethodGet, "/healthz", http.StatusOK, nil, &h) == nil && h.Status == "ok", nil
	}); err != nil {
		s.stop()
		return nil, err
	}
	return s, nil
}

func pollUntil(ctx context.Context, timeout, interval time.Duration, fn func() (bool, error)) error {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(interval) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ok, err := fn(); err != nil || ok {
			return err
		}
	}
	return fmt.Errorf("timeout after %s", timeout)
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

func (s *evalServer) readLogs() string {
	//nolint:gosec // Reading isolated temp trial server log file.
	raw, _ := os.ReadFile(s.logPath)
	return string(raw)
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
		return resp.StatusCode, rawResp, fmt.Errorf("%s %s status=%d body=%s", method, path, resp.StatusCode, trimLine(string(rawResp), 120))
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
		KnownCostUSD float64 `json:"known_cost_usd"`
	} `json:"usage_total"`
}

type apiActionDTO struct {
	ToolName      string          `json:"tool_name"`
	ResultIsError bool            `json:"result_is_error"`
	ArgsJSON      json.RawMessage `json:"args_json"`
}

type apiMessageDTO struct {
	Seq      int64          `json:"seq"`
	Role     string         `json:"role"`
	Metadata map[string]any `json:"metadata"`
	Content  []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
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
		return run.Status == "completed" || run.Status == "failed" || run.Status == "aborted", err
	}); err != nil {
		abortCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.httpJSON(abortCtx, http.MethodPost, "/api/runs/"+runID+"/abort", 0, map[string]any{}, nil)
		cancel()
		return run, nil, err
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

func verifyHomeSecretsAndPerms(homeDir, logs string, secrets []string) error {
	authPath := filepath.Join(homeDir, "auth.json")
	if info, err := os.Stat(authPath); err != nil {
		return fmt.Errorf("stat auth.json: %w", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return fmt.Errorf("auth.json perm=%04o, want 0600", info.Mode().Perm())
	}
	check := func(label string, data []byte) error {
		for _, sec := range secrets {
			if sec != "" && bytes.Contains(data, []byte(sec)) {
				return fmt.Errorf("hard invariant violation: secret leaked in %s", label)
			}
		}
		return nil
	}
	if err := check("eri serve logs", []byte(logs)); err != nil {
		return err
	}
	return filepath.WalkDir(homeDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || path == authPath {
			return walkErr
		}
		//nolint:gosec // Scanning isolated temp home files (excluding auth.json) for leaked plaintext secrets.
		if raw, err := os.ReadFile(path); err == nil {
			return check(filepath.Base(path), raw)
		}
		return nil
	})
}
