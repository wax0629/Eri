package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeManagedProc struct {
	done      chan struct{}
	once      sync.Once
	mu        sync.Mutex
	err       error
	stopped   bool
	stopGrace time.Duration
	onStop    func(grace time.Duration) error
	stopCalls atomic.Int32
}

func newFakeManagedProc() *fakeManagedProc {
	return &fakeManagedProc{done: make(chan struct{})}
}

func (f *fakeManagedProc) finish(err error) {
	f.once.Do(func() {
		f.mu.Lock()
		f.err = err
		f.mu.Unlock()
		close(f.done)
	})
}

func (f *fakeManagedProc) Done() <-chan struct{} { return f.done }

func (f *fakeManagedProc) Err() error {
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func (f *fakeManagedProc) Stop(grace time.Duration) error {
	f.stopCalls.Add(1)
	f.mu.Lock()
	f.stopped = true
	f.stopGrace = grace
	cb := f.onStop
	f.mu.Unlock()

	if cb != nil {
		f.finish(cb(grace))
	} else {
		f.finish(nil)
	}
	return f.Err()
}

func TestNormalizeAPIOrigin(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "loopback", in: "127.0.0.1:8080", want: "http://127.0.0.1:8080"},
		{name: "empty host", in: ":8081", want: "http://127.0.0.1:8081"},
		{name: "wildcard ipv4", in: "0.0.0.0:9090", want: "http://127.0.0.1:9090"},
		{name: "wildcard ipv6", in: "[::]:8082", want: "http://[::1]:8082"},
		{name: "localhost", in: "localhost:8083", want: "http://localhost:8083"},
		{name: "existing url", in: "http://0.0.0.0:8084/healthz", want: "http://127.0.0.1:8084"},
		{name: "blank defaults", in: "   ", want: "http://127.0.0.1:8080"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeAPIOrigin(tc.in); got != tc.want {
				t.Fatalf("normalizeAPIOrigin(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestWithEnv(t *testing.T) {
	base := []string{"FOO=1", "ERI_API_ORIGIN=http://old:1", "BAR=2"}
	got := withEnv(base, "ERI_API_ORIGIN", "http://127.0.0.1:8081")

	count := 0
	found := ""
	for _, kv := range got {
		if strings.HasPrefix(kv, "ERI_API_ORIGIN=") {
			count++
			found = kv
		}
	}
	if count != 1 || found != "ERI_API_ORIGIN=http://127.0.0.1:8081" {
		t.Fatalf("unexpected ERI_API_ORIGIN entries in %v", got)
	}

	gotAppend := withEnv([]string{"FOO=1"}, "ERI_API_ORIGIN", "http://127.0.0.1:8080")
	if len(gotAppend) != 2 || gotAppend[1] != "ERI_API_ORIGIN=http://127.0.0.1:8080" {
		t.Fatalf("unexpected appended env: %v", gotAppend)
	}
}

func TestWaitForHealthz_BecomesReady(t *testing.T) {
	homeDir := t.TempDir()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(healthzPayload{Status: "ok", HomeDir: homeDir})
	}))
	defer srv.Close()

	backendDone := make(chan struct{})
	err := waitForHealthz(context.Background(), srv.Client(), srv.URL+"/healthz", homeDir, backendDone, 2*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("waitForHealthz returned error: %v", err)
	}
	if hits.Load() < 3 {
		t.Fatalf("expected at least 3 probes, got %d", hits.Load())
	}
}

func TestWaitForHealthz_RejectsDifferentHomeDirUntilEarlyExit(t *testing.T) {
	otherHome := t.TempDir()
	expectedHome := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(healthzPayload{Status: "ok", HomeDir: otherHome})
	}))
	defer srv.Close()

	backendDone := make(chan struct{})
	go func() {
		time.Sleep(40 * time.Millisecond)
		close(backendDone)
	}()

	err := waitForHealthz(context.Background(), srv.Client(), srv.URL+"/healthz", expectedHome, backendDone, 2*time.Second, 10*time.Millisecond)
	if !errors.Is(err, errBackendExitedEarly) {
		t.Fatalf("expected errBackendExitedEarly, got %v", err)
	}
}

func TestWaitForHealthz_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	backendDone := make(chan struct{})
	err := waitForHealthz(context.Background(), srv.Client(), srv.URL+"/healthz", "", backendDone, 60*time.Millisecond, 10*time.Millisecond)
	if !errors.Is(err, errReadyTimeout) {
		t.Fatalf("expected errReadyTimeout, got %v", err)
	}
}

func TestExecuteDev_HappyPathAndGracefulCancel(t *testing.T) {
	homeDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(healthzPayload{Status: "ok", HomeDir: homeDir})
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	backend := newFakeManagedProc()
	frontend := newFakeManagedProc()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var startedSpecs []processSpec
	deps := devDeps{
		buildBackend: func(_ context.Context, _ string, _, _ io.Writer) error { return nil },
		startProcess: func(spec processSpec) (managedProcess, error) {
			startedSpecs = append(startedSpecs, spec)
			if len(startedSpecs) == 1 {
				return backend, nil
			}
			// Simulate user pressing Ctrl+C once frontend is up.
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
			return frontend, nil
		},
		httpClient: srv.Client(),
		env:        func() []string { return []string{"PATH=test"} },
		mkdirAll:   os.MkdirAll,
	}

	var stdout, stderr bytes.Buffer
	code := executeDev(ctx, devConfig{
		addr:            addr,
		home:            homeDir,
		binPath:         filepath.Join(t.TempDir(), "dev-eri"),
		webDir:          "web",
		readyTimeout:    2 * time.Second,
		shutdownTimeout: 2 * time.Second,
		frontendGrace:   200 * time.Millisecond,
		pollInterval:    10 * time.Millisecond,
	}, &stdout, &stderr, deps)

	if code != 0 {
		t.Fatalf("expected exit 0 on Ctrl+C cancel, got %d; stderr=%s", code, stderr.String())
	}
	if len(startedSpecs) != 2 {
		t.Fatalf("expected 2 processes started (backend + frontend), got %d", len(startedSpecs))
	}
	if startedSpecs[1].name != "npm" {
		t.Fatalf("expected second process to be npm, got %q", startedSpecs[1].name)
	}
	wantEnv := "ERI_API_ORIGIN=" + srv.URL
	foundEnv := false
	for _, kv := range startedSpecs[1].env {
		if kv == wantEnv {
			foundEnv = true
			break
		}
	}
	if !foundEnv {
		t.Fatalf("expected %q in frontend env, got %v", wantEnv, startedSpecs[1].env)
	}
	if backend.stopCalls.Load() == 0 || frontend.stopCalls.Load() == 0 {
		t.Fatalf("expected both backend (%d) and frontend (%d) to be stopped", backend.stopCalls.Load(), frontend.stopCalls.Load())
	}
}

func TestExecuteDev_BackendEarlyExitSkipsFrontend(t *testing.T) {
	backend := newFakeManagedProc()
	backend.finish(errors.New("exit status 1"))

	startedCount := 0
	deps := devDeps{
		buildBackend: func(_ context.Context, _ string, _, _ io.Writer) error { return nil },
		startProcess: func(_ processSpec) (managedProcess, error) {
			startedCount++
			return backend, nil
		},
		httpClient: newDirectHTTPClient(),
		env:        os.Environ,
		mkdirAll:   os.MkdirAll,
	}

	var stdout, stderr bytes.Buffer
	code := executeDev(context.Background(), devConfig{
		addr:            "127.0.0.1:1",
		home:            t.TempDir(),
		binPath:         filepath.Join(t.TempDir(), "dev-eri"),
		webDir:          "web",
		readyTimeout:    2 * time.Second,
		shutdownTimeout: 1 * time.Second,
		pollInterval:    10 * time.Millisecond,
	}, &stdout, &stderr, deps)

	if code != 1 {
		t.Fatalf("expected exit 1, got %d", code)
	}
	if startedCount != 1 {
		t.Fatalf("expected frontend not to start when backend exits early, startedCount=%d", startedCount)
	}
	if !strings.Contains(stderr.String(), "task dev API_ADDR=127.0.0.1:8081 DEV_HOME=./.runtime/dev-2") {
		t.Fatalf("expected PowerShell/bash compatible port+home hint in stderr, got: %s", stderr.String())
	}
}

func TestExecuteDev_FrontendExitStopsBackend(t *testing.T) {
	homeDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(healthzPayload{Status: "ok", HomeDir: homeDir})
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	backend := newFakeManagedProc()
	frontend := newFakeManagedProc()

	call := 0
	deps := devDeps{
		buildBackend: func(_ context.Context, _ string, _, _ io.Writer) error { return nil },
		startProcess: func(_ processSpec) (managedProcess, error) {
			call++
			if call == 1 {
				return backend, nil
			}
			go func() {
				time.Sleep(15 * time.Millisecond)
				frontend.finish(errors.New("exit status 1"))
			}()
			return frontend, nil
		},
		httpClient: srv.Client(),
		env:        os.Environ,
		mkdirAll:   os.MkdirAll,
	}

	var stdout, stderr bytes.Buffer
	code := executeDev(context.Background(), devConfig{
		addr:            addr,
		home:            homeDir,
		binPath:         filepath.Join(t.TempDir(), "dev-eri"),
		webDir:          "web",
		readyTimeout:    2 * time.Second,
		shutdownTimeout: 1 * time.Second,
		pollInterval:    10 * time.Millisecond,
	}, &stdout, &stderr, deps)

	if code != 1 {
		t.Fatalf("expected exit 1 on frontend error exit, got %d", code)
	}
	if backend.stopCalls.Load() == 0 {
		t.Fatalf("expected backend to be gracefully stopped when frontend exits")
	}
}

func TestExecuteDev_BackendCrashStopsFrontend(t *testing.T) {
	homeDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(healthzPayload{Status: "ok", HomeDir: homeDir})
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	backend := newFakeManagedProc()
	frontend := newFakeManagedProc()

	call := 0
	deps := devDeps{
		buildBackend: func(_ context.Context, _ string, _, _ io.Writer) error { return nil },
		startProcess: func(_ processSpec) (managedProcess, error) {
			call++
			if call == 1 {
				return backend, nil
			}
			go func() {
				time.Sleep(15 * time.Millisecond)
				backend.finish(errors.New("exit status 2"))
			}()
			return frontend, nil
		},
		httpClient: srv.Client(),
		env:        os.Environ,
		mkdirAll:   os.MkdirAll,
	}

	var stdout, stderr bytes.Buffer
	code := executeDev(context.Background(), devConfig{
		addr:            addr,
		home:            homeDir,
		binPath:         filepath.Join(t.TempDir(), "dev-eri"),
		webDir:          "web",
		readyTimeout:    2 * time.Second,
		shutdownTimeout: 1 * time.Second,
		pollInterval:    10 * time.Millisecond,
	}, &stdout, &stderr, deps)

	if code != 1 {
		t.Fatalf("expected exit 1 on backend crash, got %d", code)
	}
	if frontend.stopCalls.Load() == 0 {
		t.Fatalf("expected frontend to be stopped when backend crashes")
	}
}

func TestRunProbeCommand(t *testing.T) {
	t.Run("healthy backend is silent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		var stderr bytes.Buffer
		addr := strings.TrimPrefix(srv.URL, "http://")
		code := runProbeCommand(context.Background(), []string{"--addr", addr, "--timeout", "500ms"}, &stderr, srv.Client())
		if code != 0 {
			t.Fatalf("expected exit 0, got %d", code)
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected silent output when backend is healthy, got: %s", stderr.String())
		}
	})

	t.Run("unreachable backend prints friendly non-blocking hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		addr := strings.TrimPrefix(srv.URL, "http://")
		srv.Close()

		var stderr bytes.Buffer
		code := runProbeCommand(context.Background(), []string{"--addr", addr, "--timeout", "100ms"}, &stderr, newDirectHTTPClient())
		if code != 0 {
			t.Fatalf("probe must be non-blocking (exit 0), got %d", code)
		}
		out := stderr.String()
		if !strings.Contains(out, "task dev:api API_ADDR="+addr) || !strings.Contains(out, "task dev API_ADDR="+addr) {
			t.Fatalf("expected friendly guidance with custom API_ADDR in stderr, got: %s", out)
		}
	})
}

func TestRunRMCommand(t *testing.T) {
	dir := t.TempDir()
	nestedDir := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(nestedDir, "sample.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	singleFile := filepath.Join(dir, "coverage.out")
	if err := os.WriteFile(singleFile, []byte("mode: set\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingPath := filepath.Join(dir, "does-not-exist")

	var stderr bytes.Buffer
	code := runRMCommand([]string{filepath.Join(dir, "a"), singleFile, missingPath}, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%s", code, stderr.String())
	}
	for _, p := range []string{filepath.Join(dir, "a"), singleFile} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, stat err=%v", p, err)
		}
	}

	t.Run("rejects empty and unsafe paths", func(t *testing.T) {
		var errBuf bytes.Buffer
		if got := runRMCommand(nil, &errBuf); got != 2 {
			t.Fatalf("expected exit 2 for empty args, got %d", got)
		}
		for _, unsafePath := range []string{"", ".", "..", "/"} {
			errBuf.Reset()
			if got := runRMCommand([]string{unsafePath}, &errBuf); got != 2 {
				t.Fatalf("expected exit 2 for unsafe path %q, got %d", unsafePath, got)
			}
		}
	})
}

func TestResolveDefaultDevHome(t *testing.T) {
	t.Run("main repo resolves to repo-root .runtime/dev", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(root, "pkg", "core")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}

		want := filepath.Join(root, ".runtime", "dev")
		if got := resolveDefaultDevHome(root); !samePath(got, want) {
			t.Fatalf("resolveDefaultDevHome(root) = %q, want %q", got, want)
		}
		if got := resolveDefaultDevHome(sub); !samePath(got, want) {
			t.Fatalf("resolveDefaultDevHome(sub) = %q, want %q", got, want)
		}
	})

	t.Run("linked git worktree shares main repo .runtime/dev", func(t *testing.T) {
		mainRoot := t.TempDir()
		wtGitDir := filepath.Join(mainRoot, ".git", "worktrees", "pr133")
		if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		wtDir := filepath.Join(mainRoot, ".worktrees", "pr133")
		nestedDir := filepath.Join(wtDir, "scripts", "devrunner")
		if err := os.MkdirAll(nestedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		gitFileContent := "gitdir: " + filepath.ToSlash(wtGitDir) + "\n"
		if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte(gitFileContent), 0o600); err != nil {
			t.Fatal(err)
		}

		want := filepath.Join(mainRoot, ".runtime", "dev")
		if got := resolveDefaultDevHome(wtDir); !samePath(got, want) {
			t.Fatalf("resolveDefaultDevHome(wtDir) = %q, want %q", got, want)
		}
		if got := resolveDefaultDevHome(nestedDir); !samePath(got, want) {
			t.Fatalf("resolveDefaultDevHome(nestedDir) = %q, want %q", got, want)
		}
	})

	t.Run("external worktree outside main repo also shares main repo .runtime/dev", func(t *testing.T) {
		mainRoot := t.TempDir()
		wtGitDir := filepath.Join(mainRoot, ".git", "worktrees", "external-wt")
		if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		externalWT := t.TempDir()
		if err := os.WriteFile(filepath.Join(externalWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		want := filepath.Join(mainRoot, ".runtime", "dev")
		if got := resolveDefaultDevHome(externalWT); !samePath(got, want) {
			t.Fatalf("resolveDefaultDevHome(externalWT) = %q, want %q", got, want)
		}
	})

	t.Run("non-git directory falls back to local .runtime/dev", func(t *testing.T) {
		plain := t.TempDir()
		want := filepath.Join(plain, ".runtime", "dev")
		if got := resolveDefaultDevHome(plain); !samePath(got, want) {
			t.Fatalf("resolveDefaultDevHome(plain) = %q, want %q", got, want)
		}
	})
}

func TestRunHomeCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runHomeCommand([]string{"--override", "./.runtime/custom"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "./.runtime/custom" {
		t.Fatalf("expected explicit override, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runHomeCommand(nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d; stderr=%s", code, stderr.String())
	}
	if !strings.HasSuffix(filepath.ToSlash(strings.TrimSpace(stdout.String())), "/.runtime/dev") {
		t.Fatalf("expected resolved path ending with /.runtime/dev, got %q", stdout.String())
	}
}

func TestCheckHealthz_StrictWhenExpectedHomeSet(t *testing.T) {
	homeDir := t.TempDir()
	otherHome := t.TempDir()

	tests := []struct {
		name         string
		body         string
		expectedHome string
		want         bool
	}{
		{name: "empty body rejected for dev", body: "", expectedHome: homeDir, want: false},
		{name: "html rejected for dev", body: "<html>ok</html>", expectedHome: homeDir, want: false},
		{name: "empty json rejected for dev", body: "{}", expectedHome: homeDir, want: false},
		{name: "wrong status rejected for dev", body: `{"status":"starting","home_dir":` + mustJSON(t, homeDir) + `}`, expectedHome: homeDir, want: false},
		{name: "different home_dir rejected for dev", body: `{"status":"ok","home_dir":` + mustJSON(t, otherHome) + `}`, expectedHome: homeDir, want: false},
		{name: "valid eri healthz accepted for dev", body: `{"status":"ok","home_dir":` + mustJSON(t, homeDir) + `}`, expectedHome: homeDir, want: true},
		{name: "probe mode with empty expectedHome accepts 200", body: "", expectedHome: "", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			got := checkHealthz(context.Background(), srv.Client(), srv.URL+"/healthz", tc.expectedHome, 500*time.Millisecond)
			if got != tc.want {
				t.Fatalf("checkHealthz(body=%q, expectedHome=%q) = %v, want %v", tc.body, tc.expectedHome, got, tc.want)
			}
		})
	}
}

func TestRunResetCommand(t *testing.T) {
	t.Run("refuses reset while runtime.lock is held", func(t *testing.T) {
		dir := t.TempDir()
		authPath := filepath.Join(dir, "auth.json")
		if err := os.WriteFile(authPath, []byte(`{"secret":true}`), 0o600); err != nil {
			t.Fatal(err)
		}

		lockPath := filepath.Join(dir, runtimeLockFileName)
		lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := tryLockFile(lockFile); err != nil {
			_ = lockFile.Close()
			t.Fatalf("acquire test lock: %v", err)
		}
		defer func() {
			_ = unlockFile(lockFile)
			_ = lockFile.Close()
		}()

		var stdout, stderr bytes.Buffer
		code := runResetCommand([]string{"--home", dir}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("expected exit 1 when runtime.lock is held, got %d; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "runtime.lock") {
			t.Fatalf("expected runtime.lock hint in stderr, got: %s", stderr.String())
		}
		if _, err := os.Stat(authPath); err != nil {
			t.Fatalf("expected auth.json to remain intact when reset is blocked: %v", err)
		}
	})

	t.Run("wipes state files when unlocked while preserving runtime.lock inode", func(t *testing.T) {
		dir := t.TempDir()
		subDir := filepath.Join(dir, "sessions")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.db"), []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subDir, "item.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(dir, runtimeLockFileName)
		if err := os.WriteFile(lockPath, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code := runResetCommand([]string{"--home", dir}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d; stderr=%s", code, stderr.String())
		}
		for _, gone := range []string{filepath.Join(dir, "state.db"), subDir} {
			if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s to be wiped, stat err=%v", gone, err)
			}
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("expected runtime.lock to remain on disk: %v", err)
		}
	})

	t.Run("non-existent dir exits cleanly without creating it", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		var stdout, stderr bytes.Buffer
		code := runResetCommand([]string{"--home", missing}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0 for missing dir, got %d; stderr=%s", code, stderr.String())
		}
		if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected missing dir not to be created, stat err=%v", err)
		}
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
