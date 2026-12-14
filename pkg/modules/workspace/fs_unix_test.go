//go:build unix

package workspace_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/wax0629/eri/pkg/modules/workspace"
)

func TestSpecialFile_FIFODoesNotBlockReadEditOrWrite(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	env := openTestEnv(t)
	proj, sess := createProjectAndSession(t, env.store)

	wsDir := t.TempDir()
	fifoPath := filepath.Join(wsDir, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("unix.Mkfifo: %v", err)
	}
	if _, err := env.mgr.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatalf("BindProjectDir: %v", err)
	}

	done := make(chan error, 3)
	go func() {
		_, err := env.mgr.ReadFile(ctx, workspace.ReadFileRequest{SessionID: sess.ID, Path: "pipe.fifo"})
		done <- err
	}()
	go func() {
		_, err := env.mgr.EditFile(ctx, workspace.EditFileRequest{SessionID: sess.ID, Path: "pipe.fifo", OldText: "a", NewText: "b"})
		done <- err
	}()
	go func() {
		_, err := env.mgr.WriteFile(ctx, workspace.WriteFileRequest{SessionID: sess.ID, Path: "pipe.fifo", Content: "x"})
		done <- err
	}()

	for i := 0; i < 3; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, workspace.ErrInvalidInput) {
				t.Fatalf("FIFO op #%d = %v, want ErrInvalidInput", i+1, err)
			}
		case <-ctx.Done():
			t.Fatalf("FIFO operation blocked past timeout: %v", ctx.Err())
		}
	}
}
