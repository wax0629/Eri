// Package harness provides black-box runners, mocks, and read-only verifiers for Eri eval suites.
package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	// EnvEvalBin overrides the precompiled eri binary path used by black-box suites.
	EnvEvalBin = "ERI_EVAL_BIN"
	// EnvEvalTarget enables comma-separated target slice tests (or "all").
	EnvEvalTarget = "ERI_EVAL_TARGET"
	// DefaultAPIKey is the synthetic secret written into isolated auth.json fixtures.
	//nolint:gosec // Synthetic test-only placeholder secret for offline mock LLM.
	DefaultAPIKey = "sk-eval-secret-0000000000abcdef"
)

var (
	buildOnce sync.Once
	builtBin  string
	buildErr  error
)

// ResolveBinary returns ERI_EVAL_BIN when set, or builds ./cmd/eri once with CGO_ENABLED=0.
func ResolveBinary(t testing.TB) string {
	t.Helper()
	if envBin := strings.TrimSpace(os.Getenv(EnvEvalBin)); envBin != "" {
		abs, err := filepath.Abs(envBin)
		if err != nil {
			t.Fatalf("resolve %s: %v", EnvEvalBin, err)
		}
		//nolint:gosec // ERI_EVAL_BIN is an explicit test harness binary path override.
		if _, err := os.Stat(abs); err != nil {
			t.Fatalf("%s=%q is not accessible: %v", EnvEvalBin, abs, err)
		}
		return abs
	}
	buildOnce.Do(func() {
		root, err := findRepoRoot()
		if err != nil {
			buildErr = err
			return
		}
		dir, err := os.MkdirTemp("", "eri-eval-bin-*")
		if err != nil {
			buildErr = fmt.Errorf("create temp bin dir: %w", err)
			return
		}
		outPath := filepath.Join(dir, "eri")
		if runtime.GOOS == "windows" {
			outPath += ".exe"
		}
		//nolint:gosec // Harness intentionally builds ./cmd/eri once into a temporary directory.
		cmd := exec.Command("go", "build", "-o", outPath, "./cmd/eri")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("build ./cmd/eri: %w\n%s", err, string(output))
			return
		}
		builtBin = outPath
	})
	if buildErr != nil {
		t.Fatalf("resolve eri binary: %v", buildErr)
	}
	return builtBin
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}

// RequireTarget skips the current test unless ERI_EVAL_TARGET matches slice or "all".
func RequireTarget(t testing.TB, slice string) {
	t.Helper()
	want := strings.ToLower(strings.TrimSpace(slice))
	for _, token := range strings.Split(strings.TrimSpace(os.Getenv(EnvEvalTarget)), ",") {
		if v := strings.ToLower(strings.TrimSpace(token)); v == "all" || (v != "" && v == want) {
			return
		}
	}
	t.Skipf("target:%s not enabled (set %s=%s)", want, EnvEvalTarget, want)
}

// HomeConfig customizes the isolated --home fixture written for a test.
type HomeConfig struct {
	BaseURL string
	APIKey  string
}

// Home holds isolated per-test --home and sandbox working directories.
type Home struct {
	HomeDir  string
	WorkDir  string
	APIKey   string
	ModelRef string
}

// NewIsolatedHome creates isolated t.TempDir() home and workspace directories with models.json and 0600 auth.json.
func NewIsolatedHome(t testing.TB, cfg HomeConfig) *Home {
	t.Helper()
	homeDir, workDir := t.TempDir(), t.TempDir()
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		apiKey = DefaultAPIKey
	}
	writeJSONFile(t, filepath.Join(homeDir, "models.json"), map[string]any{
		"version": 1, "favorites": []string{"mock/mock-model"},
		"providers": map[string]any{
			"mock": map[string]any{
				"name": "MockEval", "wire_api": "openai-completions", "base_url": cfg.BaseURL,
				"models": []map[string]any{{
					"id": "mock-model", "display_name": "Mock Eval Model",
					"context_window": 64000, "max_output": 4096,
					"supports_tools": true, "inputs": []string{"text"},
				}},
			},
		},
	}, 0o600)
	writeJSONFile(t, filepath.Join(homeDir, "auth.json"), map[string]any{
		"version":   1,
		"providers": map[string]any{"mock": map[string]any{"type": "bearer", "token": apiKey}},
	}, 0o600)
	return &Home{HomeDir: homeDir, WorkDir: workDir, APIKey: apiKey, ModelRef: "mock/mock-model"}
}

func writeJSONFile(t testing.TB, path string, doc any, perm os.FileMode) {
	t.Helper()
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, raw, perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

var blockedEnvPrefixes = []string{
	"ERI_HOME=", "ERI_WEB_", "TAVILY_API_KEY=", "BRAVE_API_KEY=", "EXA_API_KEY=", "SEARXNG_URL=",
	"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "NO_PROXY=", "http_proxy=", "https_proxy=", "all_proxy=", "no_proxy=",
}

// CleanEnv builds a deterministic subprocess environment without host proxy or search leakage.
func CleanEnv(extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+len(extra)+1)
	for _, kv := range os.Environ() {
		if !slices.ContainsFunc(blockedEnvPrefixes, func(p string) bool { return strings.HasPrefix(kv, p) }) {
			env = append(env, kv)
		}
	}
	// Default to direct web connections so macOS/Windows OS system proxies never interfere with offline tests.
	if !slices.ContainsFunc(extra, func(kv string) bool { return strings.HasPrefix(kv, "ERI_WEB_PROXY=") }) {
		env = append(env, "ERI_WEB_PROXY=direct")
	}
	return append(env, extra...)
}
