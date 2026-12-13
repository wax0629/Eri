// Command devrunner provides cross-platform dev orchestration, healthz probing,
// and recursive path cleanup for Eri's Taskfile workflows.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultAPIAddr          = "127.0.0.1:8080"
	defaultDevHome          = "./.runtime/dev"
	defaultWebDir           = "web"
	defaultReadyTimeout     = 20 * time.Second
	defaultShutdownTimeout  = 12 * time.Second // covers eri serve's 5s HTTP drain + 5s runtime shutdown + headroom
	defaultFrontendGrace    = 1 * time.Second
	defaultPollInterval     = 100 * time.Millisecond
	defaultProbeTimeout     = 500 * time.Millisecond
	maxHealthzBodyBytes     = 64 << 10
	perHealthzProbeTimeout  = 1 * time.Second
	defaultWebDevDisplayURL = "http://localhost:5179"
	runtimeLockFileName     = "runtime.lock"
)

type devConfig struct {
	addr            string
	home            string
	binPath         string
	webDir          string
	readyTimeout    time.Duration
	shutdownTimeout time.Duration
	frontendGrace   time.Duration
	pollInterval    time.Duration
}

type devDeps struct {
	buildBackend func(ctx context.Context, binPath string, stdout, stderr io.Writer) error
	startProcess func(spec processSpec) (managedProcess, error)
	httpClient   *http.Client
	env          func() []string
	mkdirAll     func(path string, perm os.FileMode) error
}

type healthzPayload struct {
	Status  string `json:"status"`
	HomeDir string `json:"home_dir"`
}

var (
	errBackendExitedEarly = errors.New("backend exited before becoming ready")
	errReadyTimeout       = errors.New("timed out waiting for backend /healthz")
	errHomeLocked         = errors.New("dev home is locked by an active Eri process")
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "dev":
		return runDevCommand(ctx, args[1:], stdout, stderr, defaultDevDeps())
	case "home":
		return runHomeCommand(args[1:], stdout, stderr)
	case "probe":
		return runProbeCommand(ctx, args[1:], stderr, newDirectHTTPClient())
	case "reset":
		return runResetCommand(args[1:], stdout, stderr)
	case "rm":
		return runRMCommand(args[1:], stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown devrunner subcommand %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: devrunner <subcommand> [flags]")
	_, _ = fmt.Fprintln(w, "Subcommands:")
	_, _ = fmt.Fprintln(w, "  dev    Build and run Eri API + Vite dev server with cross-platform process tree cleanup")
	_, _ = fmt.Fprintln(w, "  home   Resolve the unified repo-level dev home directory (shared across git worktrees)")
	_, _ = fmt.Fprintln(w, "  probe  Non-blocking check of Eri API /healthz with friendly guidance")
	_, _ = fmt.Fprintln(w, "  reset  Safely wipe a dev home directory after acquiring its runtime.lock")
	_, _ = fmt.Fprintln(w, "  rm     Cross-platform recursive removal (os.RemoveAll)")
}

func defaultDevDeps() devDeps {
	return devDeps{
		buildBackend: defaultBuildBackend,
		startProcess: startManagedProcess,
		httpClient:   newDirectHTTPClient(),
		env:          os.Environ,
		mkdirAll:     os.MkdirAll,
	}
}

func newDirectHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
}

func defaultBinPath() string {
	name := "dev-eri"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(".runtime", name)
}

func defaultFrontendGraceForOS() time.Duration {
	if runtime.GOOS == "windows" {
		// On Windows, npm runs through cmd.exe (npm.cmd), where CTRL_BREAK_EVENT
		// triggers noisy batch termination prompts/errors instead of clean Vite shutdown.
		// Terminating the frontend's Job Object directly cleans the entire npm/node/vite
		// subtree immediately while dev-eri still completes graceful CTRL_BREAK_EVENT shutdown.
		return 0
	}
	return defaultFrontendGrace
}

func defaultBuildBackend(ctx context.Context, binPath string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "./cmd/eri")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func runDevCommand(ctx context.Context, args []string, stdout, stderr io.Writer, deps devDeps) int {
	fs := flag.NewFlagSet("dev", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", defaultAPIAddr, "backend listen address")
	home := fs.String("home", "", "backend runtime home directory (defaults to shared repo .runtime/dev)")
	binPath := fs.String("bin", defaultBinPath(), "temporary backend binary path")
	webDir := fs.String("web-dir", defaultWebDir, "frontend directory passed to npm --prefix")
	readyTimeout := fs.Duration("ready-timeout", defaultReadyTimeout, "max time to wait for backend /healthz")
	shutdownTimeout := fs.Duration("shutdown-timeout", defaultShutdownTimeout, "graceful shutdown timeout for backend")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	resolvedHome := strings.TrimSpace(*home)
	if resolvedHome == "" {
		resolvedHome = resolveDefaultDevHomeFromWD()
	}

	cfg := devConfig{
		addr:            strings.TrimSpace(*addr),
		home:            resolvedHome,
		binPath:         strings.TrimSpace(*binPath),
		webDir:          strings.TrimSpace(*webDir),
		readyTimeout:    *readyTimeout,
		shutdownTimeout: *shutdownTimeout,
		frontendGrace:   defaultFrontendGraceForOS(),
		pollInterval:    defaultPollInterval,
	}
	if cfg.addr == "" || cfg.home == "" || cfg.binPath == "" || cfg.webDir == "" {
		_, _ = fmt.Fprintln(stderr, "✖ [dev] --addr、--home、--bin 与 --web-dir 均不能为空")
		return 2
	}
	if cfg.readyTimeout <= 0 {
		cfg.readyTimeout = defaultReadyTimeout
	}
	if cfg.shutdownTimeout <= 0 {
		cfg.shutdownTimeout = defaultShutdownTimeout
	}

	return executeDev(ctx, cfg, stdout, stderr, deps)
}

func executeDev(ctx context.Context, cfg devConfig, stdout, stderr io.Writer, deps devDeps) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.httpClient == nil {
		deps.httpClient = newDirectHTTPClient()
	}
	if deps.env == nil {
		deps.env = os.Environ
	}
	if deps.mkdirAll == nil {
		deps.mkdirAll = os.MkdirAll
	}
	if cfg.pollInterval <= 0 {
		cfg.pollInterval = defaultPollInterval
	}
	if cfg.frontendGrace < 0 {
		cfg.frontendGrace = defaultFrontendGraceForOS()
	}

	_, _ = fmt.Fprintf(stdout, "==> [dev] 构建临时后端 %s...\n", filepath.ToSlash(cfg.binPath))
	if dir := filepath.Dir(cfg.binPath); dir != "" && dir != "." {
		if err := deps.mkdirAll(dir, 0o755); err != nil {
			_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 创建临时目录 %s 失败：%v\n\n", dir, err)
			return 1
		}
	}

	if err := deps.buildBackend(ctx, cfg.binPath, stdout, stderr); err != nil {
		if ctx.Err() != nil {
			return 0
		}
		_, _ = fmt.Fprint(stderr, "\n✖ [dev] 后端编译失败，请先修复上述 Go 编译错误\n\n")
		return 1
	}

	execBin := cfg.binPath
	if abs, err := filepath.Abs(cfg.binPath); err == nil {
		execBin = abs
	}

	origin := normalizeAPIOrigin(cfg.addr)
	healthURL := origin + "/healthz"
	_, _ = fmt.Fprintf(stdout, "==> [dev] 启动全栈联调：API=%s | Web=%s (home=%s)\n", origin, defaultWebDevDisplayURL, cfg.home)

	backend, err := deps.startProcess(processSpec{
		name:   execBin,
		args:   []string{"serve", "--home", cfg.home, "--addr", cfg.addr},
		stdout: stdout,
		stderr: stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 启动后端进程失败：%v\n\n", err)
		return 1
	}
	defer func() { _ = backend.Stop(cfg.shutdownTimeout) }()

	if err := waitForHealthz(ctx, deps.httpClient, healthURL, cfg.home, backend.Done(), cfg.readyTimeout, cfg.pollInterval); err != nil {
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
			_, _ = fmt.Fprintln(stderr, "\n==> [dev] 收到中断信号，正在清理后端进程...")
			_ = backend.Stop(cfg.shutdownTimeout)
			return 0
		case errors.Is(err, errBackendExitedEarly):
			_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 后端未能监听 %s（进程已提前退出，可能端口已被占用或 runtime.lock 被另一实例持有）\n", cfg.addr)
			_, _ = fmt.Fprint(stderr, "  HINT: 若需多工作树同时运行，请同时换端口与独立目录：task dev API_ADDR=127.0.0.1:8081 DEV_HOME=./.runtime/dev-2\n\n")
			return 1
		case errors.Is(err, errReadyTimeout):
			_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 等待后端就绪超时（%s 未在 %s 内返回 200 OK）\n", healthURL, cfg.readyTimeout)
			_, _ = fmt.Fprintf(stderr, "  HINT: 可单独运行查看启动日志：task dev:api API_ADDR=%s\n\n", cfg.addr)
			_ = backend.Stop(cfg.shutdownTimeout)
			return 1
		default:
			_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 探测后端就绪失败：%v\n\n", err)
			_ = backend.Stop(cfg.shutdownTimeout)
			return 1
		}
	}

	frontend, err := deps.startProcess(processSpec{
		name:   "npm",
		args:   []string{"--prefix", cfg.webDir, "run", "dev"},
		env:    withEnv(deps.env(), "ERI_API_ORIGIN", origin),
		stdout: stdout,
		stderr: stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 启动前端 Vite 失败：%v\n", err)
		_, _ = fmt.Fprint(stderr, "  HINT: 确认 Node.js 22+ 与 npm 已安装并位于 PATH 中\n\n")
		_ = backend.Stop(cfg.shutdownTimeout)
		return 1
	}
	defer func() { _ = frontend.Stop(cfg.frontendGrace) }()

	select {
	case <-ctx.Done():
		_, _ = fmt.Fprintln(stderr, "\n==> [dev] 收到中断信号，正在优雅关闭前后端进程...")
		stopProcesses(frontend, cfg.frontendGrace, backend, cfg.shutdownTimeout)
		_, _ = fmt.Fprintln(stderr, "✓ [dev] 前后端进程已清理")
		return 0
	case <-backend.Done():
		_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 后端进程意外退出（%s），正在停止前端 Vite...\n", formatExitErr(backend.Err()))
		_ = frontend.Stop(cfg.frontendGrace)
		return 1
	case <-frontend.Done():
		frontErr := frontend.Err()
		if frontErr != nil {
			_, _ = fmt.Fprintf(stderr, "\n✖ [dev] 前端 Vite 异常退出（%s），正在优雅关闭后端...\n", formatExitErr(frontErr))
		} else {
			_, _ = fmt.Fprintln(stderr, "\n==> [dev] 前端 Vite 已退出，正在优雅关闭后端...")
		}
		_ = backend.Stop(cfg.shutdownTimeout)
		if frontErr != nil {
			return 1
		}
		return 0
	}
}

func stopProcesses(frontend managedProcess, frontendGrace time.Duration, backend managedProcess, backendGrace time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = frontend.Stop(frontendGrace)
	}()
	go func() {
		defer wg.Done()
		_ = backend.Stop(backendGrace)
	}()
	wg.Wait()
}

func waitForHealthz(
	ctx context.Context,
	client *http.Client,
	healthURL string,
	expectedHome string,
	backendDone <-chan struct{},
	timeout time.Duration,
	interval time.Duration,
) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-backendDone:
			return errBackendExitedEarly
		default:
		}

		if checkHealthz(ctx, client, healthURL, expectedHome, perHealthzProbeTimeout) {
			// Guard against the race where a stale instance answered /healthz just as our backend failed to bind.
			select {
			case <-backendDone:
				return errBackendExitedEarly
			default:
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-backendDone:
			return errBackendExitedEarly
		case <-deadline.C:
			return errReadyTimeout
		case <-ticker.C:
		}
	}
}

func checkHealthz(ctx context.Context, client *http.Client, healthURL, expectedHome string, timeout time.Duration) bool {
	if client == nil {
		client = newDirectHTTPClient()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHealthzBodyBytes))
	if resp.StatusCode != http.StatusOK {
		return false
	}

	if expectedHome == "" {
		return true
	}
	if readErr != nil || len(body) == 0 {
		return false
	}
	var payload healthzPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	if payload.Status != "ok" || strings.TrimSpace(payload.HomeDir) == "" {
		return false
	}
	return samePath(payload.HomeDir, expectedHome)
}

func runHomeCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("home", flag.ContinueOnError)
	fs.SetOutput(stderr)

	override := fs.String("override", "", "explicit DEV_HOME override; empty resolves shared repo .runtime/dev")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if v := strings.TrimSpace(*override); v != "" {
		_, _ = fmt.Fprintln(stdout, v)
		return 0
	}
	_, _ = fmt.Fprintln(stdout, resolveDefaultDevHomeFromWD())
	return 0
}

func resolveDefaultDevHomeFromWD() string {
	cwd, err := os.Getwd()
	if err != nil {
		return defaultDevHome
	}
	return resolveDefaultDevHome(cwd)
}

// resolveDefaultDevHome locates the main repository root (resolving linked git
// worktrees via .git/commondir) and returns <repo-root>/.runtime/dev so all
// worktrees share one persistent local dev environment without touching ~/.eri.
func resolveDefaultDevHome(startDir string) string {
	dir := strings.TrimSpace(startDir)
	if dir == "" {
		return defaultDevHome
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}

	cur := dir
	for {
		dotGit := filepath.Join(cur, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return filepath.Join(cur, ".runtime", "dev")
			}
			if root, ok := resolveWorktreeMainRoot(cur, dotGit); ok {
				return filepath.Join(root, ".runtime", "dev")
			}
			return filepath.Join(cur, ".runtime", "dev")
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return filepath.Join(dir, ".runtime", "dev")
}

func resolveWorktreeMainRoot(worktreeDir, dotGitFile string) (string, bool) {
	data, err := os.ReadFile(dotGitFile)
	if err != nil {
		return "", false
	}
	var gitDir string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "gitdir:"); ok {
			gitDir = strings.TrimSpace(rest)
			break
		}
	}
	if gitDir == "" {
		return "", false
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	commonData, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return "", false
	}
	commonDir := strings.TrimSpace(string(commonData))
	if commonDir == "" {
		return "", false
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	commonDir = filepath.Clean(commonDir)
	if filepath.Base(commonDir) != ".git" {
		return "", false
	}
	return filepath.Dir(commonDir), true
}

func runProbeCommand(ctx context.Context, args []string, stderr io.Writer, client *http.Client) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", defaultAPIAddr, "backend listen address to probe")
	timeout := fs.Duration("timeout", defaultProbeTimeout, "probe request timeout")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	trimmedAddr := strings.TrimSpace(*addr)
	if trimmedAddr == "" {
		trimmedAddr = defaultAPIAddr
	}
	if *timeout <= 0 {
		*timeout = defaultProbeTimeout
	}

	origin := normalizeAPIOrigin(trimmedAddr)
	healthURL := origin + "/healthz"
	if checkHealthz(ctx, client, healthURL, "", *timeout) {
		return 0
	}

	apiCmd := "task dev:api"
	devCmd := "task dev"
	if trimmedAddr != defaultAPIAddr {
		apiCmd = fmt.Sprintf("task dev:api API_ADDR=%s", trimmedAddr)
		devCmd = fmt.Sprintf("task dev API_ADDR=%s", trimmedAddr)
	}
	_, _ = fmt.Fprintf(stderr, "! [dev:web] 未检测到后端监听 %s（Vite 仍将继续启动）\n", healthURL)
	_, _ = fmt.Fprintf(stderr, "  HINT: 请另开终端运行 `%s`，或改用一键全栈启动：`%s`\n", apiCmd, devCmd)
	return 0
}

func runResetCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	fs.SetOutput(stderr)

	home := fs.String("home", "", "dev home directory to reset (defaults to shared repo .runtime/dev)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	target := strings.TrimSpace(*home)
	if target == "" {
		target = resolveDefaultDevHomeFromWD()
	}
	if isUnsafeRMPath(target) {
		_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 拒绝重置不安全路径 %q\n", target)
		return 2
	}

	info, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stdout, "✓ [dev:reset] 本地开发目录 %s 不存在，无需重置\n", target)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 检查目录 %s 失败：%v\n", target, err)
		return 1
	}
	if !info.IsDir() {
		if err := os.Remove(target); err != nil {
			_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 清理 %s 失败：%v\n", target, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "✓ [dev:reset] 已重置本地开发目录 %s\n", target)
		return 0
	}

	lockPath := filepath.Join(target, runtimeLockFileName)
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 打开锁文件 %s 失败：%v\n", lockPath, err)
		return 1
	}
	if err := tryLockFile(lockFile); err != nil {
		_ = lockFile.Close()
		if errors.Is(err, errHomeLocked) {
			_, _ = fmt.Fprintf(stderr, "\n✖ [dev:reset] 目录 %s 正被运行中的 Eri 实例占用（runtime.lock 已加锁），拒绝重置\n", target)
			_, _ = fmt.Fprint(stderr, "  HINT: 请先停止正在运行的 task dev / task dev:api 后再重试\n\n")
			return 1
		}
		_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 加锁 %s 失败：%v\n", lockPath, err)
		return 1
	}
	defer func() {
		_ = unlockFile(lockFile)
		_ = lockFile.Close()
	}()

	entries, err := os.ReadDir(target)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 读取目录 %s 失败：%v\n", target, err)
		return 1
	}

	// Preserve runtime.lock on disk while holding its exclusive lock so concurrent
	// backends contend on the exact same inode (avoiding POSIX unlink races and
	// Windows open-handle deletion failures) while all state files are wiped clean.
	for _, entry := range entries {
		if entry.Name() == runtimeLockFileName {
			continue
		}
		p := filepath.Join(target, entry.Name())
		if err := os.RemoveAll(p); err != nil {
			_, _ = fmt.Fprintf(stderr, "✖ [dev:reset] 清理 %s 失败：%v\n", p, err)
			return 1
		}
	}

	_, _ = fmt.Fprintf(stdout, "✓ [dev:reset] 已重置本地开发目录 %s\n", target)
	return 0
}

func runRMCommand(args []string, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "Usage: devrunner rm <path> [path...]")
		return 2
	}

	failed := false
	for _, raw := range args {
		p := strings.TrimSpace(raw)
		if isUnsafeRMPath(p) {
			_, _ = fmt.Fprintf(stderr, "✖ [rm] 拒绝清理不安全路径 %q\n", raw)
			return 2
		}
		if err := os.RemoveAll(p); err != nil {
			_, _ = fmt.Fprintf(stderr, "✖ [rm] 清理 %s 失败：%v\n", p, err)
			failed = true
		}
	}
	if failed {
		return 1
	}
	return 0
}

func isUnsafeRMPath(p string) bool {
	if p == "" {
		return true
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == ".." || clean == "/" || clean == `\` {
		return true
	}
	if abs, err := filepath.Abs(clean); err == nil {
		vol := filepath.VolumeName(abs)
		if abs == vol+string(os.PathSeparator) || abs == vol {
			return true
		}
	}
	return false
}

func normalizeAPIOrigin(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return "http://" + defaultAPIAddr
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return strings.TrimRight(trimmed, "/")
		}
		u.Host = normalizeHostPort(u.Host)
		u.Path = ""
		u.RawQuery = ""
		u.Fragment = ""
		return strings.TrimRight(u.String(), "/")
	}
	return "http://" + normalizeHostPort(trimmed)
}

func normalizeHostPort(hostPort string) string {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return hostPort
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}

func samePath(a, b string) bool {
	normA := canonicalPath(a)
	normB := canonicalPath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(normA, normB)
	}
	return normA == normB
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func withEnv(base []string, key, value string) []string {
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && envKeyEqual(k, key) {
			if !replaced {
				out = append(out, key+"="+value)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, key+"="+value)
	}
	return out
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func formatExitErr(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}
