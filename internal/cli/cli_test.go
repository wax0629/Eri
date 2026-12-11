package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/pkg/core"
)

func TestRunBasicCommands(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{
			name:     "no args prints usage",
			args:     nil,
			wantCode: 2,
			wantErr:  "Usage:",
		},
		{
			name:     "help",
			args:     []string{"help"},
			wantCode: 0,
			wantOut:  "  ls       ",
		},
		{
			name:     "version",
			args:     []string{"version"},
			wantCode: 0,
			wantOut:  "eri " + cli.Version,
		},
		{
			name:     "unknown command",
			args:     []string{"bogus"},
			wantCode: 2,
			wantErr:  "unknown command",
		},
		{
			name:     "serve invalid flag",
			args:     []string{"serve", "--nope"},
			wantCode: 2,
			wantErr:  "flag provided but not defined",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), tc.args, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("Run(%v) code = %d, want %d (stderr=%q)", tc.args, code, tc.wantCode, stderr.String())
			}
			if tc.wantOut != "" && !strings.Contains(stdout.String(), tc.wantOut) {
				t.Fatalf("stdout = %q, want substring %q", stdout.String(), tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantErr)
			}
		})
	}
}

func TestRunServeGracefulShutdownAndIsolatedHome(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "dev-home")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var stdout, stderr bytes.Buffer
	code := cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("Run(serve) code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "eri listening on http://127.0.0.1:") {
		t.Fatalf("stdout = %q, want listening banner", stdout.String())
	}

	info, err := os.Stat(home)
	if err != nil {
		t.Fatalf("expected isolated home dir %q to be created: %v", home, err)
	}
	if !info.IsDir() {
		t.Fatalf("expected %q to be a directory", home)
	}
}

func TestRunServeWritesEndpointLockBlocksSecondServeAndAllowsReadOnlyLS(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "serve-home")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout1, stderr1 bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout1, &stderr1)
	}()

	// Wait until server.json is published by the live eri serve instance.
	var ep core.ServerEndpoint
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		ep, err = core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" && ep.InstanceID != "" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-doneCh
			t.Fatalf("timed out waiting for server.json (stdout=%q stderr=%q)", stdout1.String(), stderr1.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Second concurrent eri serve on the same ERI_HOME must fail fast with scheduler lock error.
	var stdout2, stderr2 bytes.Buffer
	if code := cli.Run(context.Background(), []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout2, &stderr2); code == 0 {
		cancel()
		<-doneCh
		t.Fatal("second concurrent eri serve succeeded, want fail-fast scheduler lock error")
	}
	if !strings.Contains(stderr2.String(), "locked") {
		t.Fatalf("second serve stderr = %q, want scheduler lock error", stderr2.String())
	}

	// Read-only `eri ls` MUST succeed unblocked while `eri serve` holds runtime.lock.
	var lsOut, lsErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"ls", "--home", home, "--json"}, &lsOut, &lsErr); code != 0 {
		t.Fatalf("eri ls while serve active failed (code=%d stderr=%q)", code, lsErr.String())
	}

	cancel()
	if code := <-doneCh; code != 0 {
		t.Fatalf("first serve exit code = %d, want 0 (stderr=%q)", code, stderr1.String())
	}
	if _, err := core.ReadServerEndpoint(home); !os.IsNotExist(err) {
		t.Fatalf("server.json should be removed on clean shutdown, got err=%v", err)
	}
}

func TestRunServeGracefulShutdownWithActiveSSEClient(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "serve-sse-home")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- cli.Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
	}()

	var ep core.ServerEndpoint
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		ep, err = core.ReadServerEndpoint(home)
		if err == nil && ep.Addr != "" && ep.InstanceID != "" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-doneCh
			t.Fatalf("timed out waiting for server.json (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ep.Addr+"/api/events", nil)
	if err != nil {
		cancel()
		<-doneCh
		t.Fatalf("NewRequest: %v", err)
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		<-doneCh
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		cancel()
		<-doneCh
		t.Fatalf("GET /api/events status = %d, want 200", resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != ": connected" {
		cancel()
		<-doneCh
		t.Fatalf("initial SSE line = (%q, %v), want \": connected\"", line, err)
	}

	// Trigger SIGTERM/Ctrl+C equivalent while an active SSE client is connected.
	// Shutdown must complete promptly with exit code 0 rather than hitting the 5s timeout.
	shutdownStart := time.Now()
	cancel()

	var exitCode int
	select {
	case exitCode = <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("eri serve did not shut down promptly with an active SSE client")
	}
	if exitCode != 0 {
		t.Fatalf("eri serve exit code = %d, want 0 (elapsed=%v stderr=%q)", exitCode, time.Since(shutdownStart), stderr.String())
	}
	if elapsed := time.Since(shutdownStart); elapsed >= 3*time.Second {
		t.Fatalf("eri serve shutdown took %v, expected prompt exit well below 5s timeout", elapsed)
	}

	// Active SSE client should observe clean EOF after server shutdown.
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("reading remaining SSE stream after shutdown: %v", err)
	}
	if strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("unexpected trailing SSE data after shutdown: %q", string(rest))
	}
	if _, err := core.ReadServerEndpoint(home); !os.IsNotExist(err) {
		t.Fatalf("server.json should be removed on clean shutdown, got err=%v", err)
	}
}
