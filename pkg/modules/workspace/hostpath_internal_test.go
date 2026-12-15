package workspace

import (
	"errors"
	"testing"
)

// TestValidateHostPlatformPath_BothOS verifies P1-2 cross-OS guard behavior for both Unix and Windows
// path separators regardless of which OS runs the test suite.
func TestValidateHostPlatformPath_BothOS(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		sep     byte
		isAbs   bool
		wantErr bool
	}{
		{name: "unix_abs", raw: "/tmp/a.txt", sep: '/', isAbs: true, wantErr: false},
		{name: "unix_rel", raw: "src/main.go", sep: '/', isAbs: false, wantErr: false},
		{name: "unix_parent_rel", raw: "../sibling/a.go", sep: '/', isAbs: false, wantErr: false},
		{name: "unix_rejects_windows_drive_slash", raw: "C:/Windows/win.ini", sep: '/', isAbs: false, wantErr: true},
		{name: "unix_rejects_windows_drive_backslash", raw: `C:\Windows\win.ini`, sep: '/', isAbs: false, wantErr: true},
		{name: "unix_rejects_drive_relative", raw: "c:foo.txt", sep: '/', isAbs: false, wantErr: true},
		{name: "windows_drive_abs", raw: `C:\dir\file.txt`, sep: '\\', isAbs: true, wantErr: false},
		{name: "windows_unc_abs", raw: `\\server\share\file.txt`, sep: '\\', isAbs: true, wantErr: false},
		{name: "windows_rel", raw: "src/main.go", sep: '\\', isAbs: false, wantErr: false},
		{name: "windows_rejects_unix_slash_abs", raw: "/tmp/eri/out.txt", sep: '\\', isAbs: false, wantErr: true},
		{name: "windows_rejects_rooted_backslash", raw: `\tmp\eri\out.txt`, sep: '\\', isAbs: false, wantErr: true},
		{name: "windows_rejects_drive_relative", raw: "c:foo.txt", sep: '\\', isAbs: false, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateHostPlatformPath(tc.raw, tc.sep, tc.isAbs)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("validateHostPlatformPath(%q, %q, %v) = %v, want ErrInvalidInput", tc.raw, tc.sep, tc.isAbs, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateHostPlatformPath(%q, %q, %v) unexpected err = %v", tc.raw, tc.sep, tc.isAbs, err)
			}
		})
	}
}
