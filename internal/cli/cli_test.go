package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/cli"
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
