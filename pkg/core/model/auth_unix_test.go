//go:build unix

package model_test

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/wax0629/eri/pkg/core/model"
)

func TestAuthStoreRejectsNonRegularCredentialFile(t *testing.T) {
	t.Parallel()

	fifoPath := filepath.Join(t.TempDir(), "fifo-auth.json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s) error: %v", fifoPath, err)
	}
	if _, err := model.OpenAuthStore(fifoPath); !errors.Is(err, model.ErrInsecureCredentialFile) {
		t.Fatalf("OpenAuthStore(fifo) err = %v, want ErrInsecureCredentialFile", err)
	}
}
