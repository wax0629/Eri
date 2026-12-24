//go:build unix

package workspace

import (
	"errors"
	"syscall"
	"testing"
)

func TestClassifyHostFSErrUnixErrnos(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		err     error
		wantErr error
	}{
		{"EROFS maps to ErrPermissionDenied", syscall.EROFS, ErrPermissionDenied},
		{"ENOTDIR maps to ErrNotDirectory", syscall.ENOTDIR, ErrNotDirectory},
		{"ENAMETOOLONG maps to ErrInvalidInput", syscall.ENAMETOOLONG, ErrInvalidInput},
		{"ELOOP maps to ErrInvalidInput", syscall.ELOOP, ErrInvalidInput},
		{"EINVAL maps to ErrInvalidInput", syscall.EINVAL, ErrInvalidInput},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyHostFSErr(tc.err)
			if !errors.Is(got, tc.wantErr) {
				t.Fatalf("classifyHostFSErr(%v) = %v, want %v", tc.err, got, tc.wantErr)
			}
		})
	}
}
