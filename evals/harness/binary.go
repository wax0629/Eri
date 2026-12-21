// Package harness provides black-box runners, mocks, and read-only verifiers for Eri eval suites.
package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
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
	buildMu     sync.Mutex
	builtBin    string
	builtBinDir string
	buildErr    error
	buildDone   bool
)

// ResolveBinary returns ERI_EVAL_BIN when set, or builds ./cmd/eri once with CGO_ENABLED=0.
func ResolveBinary(t testing.TB) string {
	t.Helper()
	bin, err := ResolveBinaryPath()
	if err != nil {
		t.Fatalf("resolve eri binary: %v", err)
	}
	return bin
}

// ResolveBinaryPath returns ERI_EVAL_BIN when set, or builds ./cmd/eri once with CGO_ENABLED=0.
func ResolveBinaryPath() (string, error) {
	if envBin := strings.TrimSpace(os.Getenv(EnvEvalBin)); envBin != "" {
		return resolveEnvBinaryPath(envBin)
	}
	buildMu.Lock()
	defer buildMu.Unlock()
	if !buildDone {
		buildDone = true
		builtBin, builtBinDir, buildErr = buildRepoBinary()
	}
	return builtBin, buildErr
}

// CleanupBuiltBinary removes the temporary directory created by auto-building ./cmd/eri.
func CleanupBuiltBinary() {
	buildMu.Lock()
	dir := builtBinDir
	builtBinDir = ""
	builtBin = ""
	buildDone = false
	buildErr = nil
	buildMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func resolveEnvBinaryPath(raw string) (string, error) {
	candidates := []string{raw}
	if !filepath.IsAbs(raw) {
		if root, err := FindRepoRoot(); err == nil {
			candidates = append(candidates, filepath.Join(root, raw))
		}
	}
	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		//nolint:gosec // ERI_EVAL_BIN is an explicit test harness binary path override.
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return abs, nil
		}
	}
	return "", fmt.Errorf("%s=%q is not an accessible binary file (checked %v)", EnvEvalBin, raw, candidates)
}

func buildRepoBinary() (string, string, error) {
	root, err := FindRepoRoot()
	if err != nil {
		return "", "", err
	}
	dir, err := os.MkdirTemp("", "eri-eval-bin-*")
	if err != nil {
		return "", "", fmt.Errorf("create temp bin dir: %w", err)
	}
	outPath := filepath.Join(dir, "eri")
	if runtime.GOOS == "windows" {
		outPath += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	//nolint:gosec // Harness intentionally builds ./cmd/eri once into a temporary directory.
	cmd := exec.CommandContext(ctx, "go", "build", "-o", outPath, "./cmd/eri")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("build ./cmd/eri: %w\n%s", err, string(output))
	}
	return outPath, dir, nil
}

// FindRepoRoot walks upward from the current working directory until go.mod is found.
func FindRepoRoot() (string, error) {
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
	BaseURL       string
	APIKey        string
	ContextWindow int
	MaxOutput     int
}

// Home holds isolated per-test --home, user home, and sandbox working directories.
type Home struct {
	HomeDir     string
	UserHomeDir string
	WorkDir     string
	APIKey      string
	ModelRef    string
}

// NewIsolatedHome creates isolated t.TempDir() directories with models.json and 0600 auth.json.
func NewIsolatedHome(t testing.TB, cfg HomeConfig) *Home {
	t.Helper()
	homeDir, userHomeDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		apiKey = DefaultAPIKey
	}
	ctxWindow := cfg.ContextWindow
	if ctxWindow <= 0 {
		ctxWindow = 64000
	}
	maxOutput := cfg.MaxOutput
	if maxOutput <= 0 {
		maxOutput = 4096
	}
	writeJSONFile(t, filepath.Join(homeDir, "models.json"), map[string]any{
		"version": 1, "favorites": []string{"mock/mock-model"},
		"providers": map[string]any{
			"mock": map[string]any{
				"name": "MockEval", "wire_api": "openai-completions", "base_url": cfg.BaseURL,
				"models": []map[string]any{{
					"id": "mock-model", "display_name": "Mock Eval Model",
					"context_window": ctxWindow, "max_output": maxOutput,
					"supports_tools": true, "inputs": []string{"text"},
				}},
			},
		},
	}, 0o600)
	writeJSONFile(t, filepath.Join(homeDir, "auth.json"), map[string]any{
		"version":   1,
		"providers": map[string]any{"mock": map[string]any{"type": "bearer", "token": apiKey}},
	}, 0o600)
	return &Home{
		HomeDir:     homeDir,
		UserHomeDir: userHomeDir,
		WorkDir:     workDir,
		APIKey:      apiKey,
		ModelRef:    "mock/mock-model",
	}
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

var allowedEnvKeys = map[string]bool{
	"PATH": true, "TMPDIR": true, "TEMP": true, "TMP": true, "TZ": true,
	"LANG": true, "TERM": true, "SHELL": true, "USER": true, "LOGNAME": true,
	"SYSTEMROOT": true, "COMSPEC": true, "WINDIR": true, "PATHEXT": true,
}

// CleanEnv builds a minimal allowlisted subprocess environment isolated from host user dirs, proxies, and secrets.
func CleanEnv(userHomeDir string, extra ...string) []string {
	merged := make(map[string]string, len(allowedEnvKeys)+len(extra)+6)
	order := make([]string, 0, len(allowedEnvKeys)+len(extra)+6)
	set := func(k, v string) {
		if _, exists := merged[k]; !exists {
			order = append(order, k)
		}
		merged[k] = v
	}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if allowedEnvKeys[upper] || strings.HasPrefix(upper, "LC_") {
			set(k, v)
		}
	}
	if userHomeDir != "" {
		set("HOME", userHomeDir)
		set("USERPROFILE", userHomeDir)
		set("XDG_CONFIG_HOME", filepath.Join(userHomeDir, ".config"))
		set("XDG_DATA_HOME", filepath.Join(userHomeDir, ".local", "share"))
		set("XDG_CACHE_HOME", filepath.Join(userHomeDir, ".cache"))
	}
	// Default to direct web connections so macOS/Windows OS system proxies never interfere with offline tests.
	set("ERI_WEB_PROXY", "direct")
	for _, kv := range extra {
		if k, v, ok := strings.Cut(kv, "="); ok {
			set(k, v)
		}
	}
	env := make([]string, 0, len(order))
	for _, k := range order {
		env = append(env, k+"="+merged[k])
	}
	return env
}
