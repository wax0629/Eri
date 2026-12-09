package core_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/wax0629/eri/pkg/core"
)

func TestResolveHomePrecedence(t *testing.T) {
	tempEnv := filepath.Join(t.TempDir(), "env-home")
	tempExplicit := filepath.Join(t.TempDir(), "explicit-home")

	t.Setenv(core.EnvHome, tempEnv)

	gotExplicit, err := core.ResolveHome(tempExplicit)
	if err != nil {
		t.Fatalf("ResolveHome(explicit) unexpected error: %v", err)
	}
	if gotExplicit != filepath.Clean(tempExplicit) {
		t.Fatalf("ResolveHome(explicit) = %q, want %q", gotExplicit, filepath.Clean(tempExplicit))
	}

	gotEnv, err := core.ResolveHome("")
	if err != nil {
		t.Fatalf("ResolveHome(env) unexpected error: %v", err)
	}
	if gotEnv != filepath.Clean(tempEnv) {
		t.Fatalf("ResolveHome(env) = %q, want %q", gotEnv, filepath.Clean(tempEnv))
	}

	t.Setenv(core.EnvHome, "")
	gotDefault, err := core.ResolveHome("")
	if err != nil {
		t.Fatalf("ResolveHome(default) unexpected error: %v", err)
	}
	if filepath.Base(gotDefault) != core.DefaultHomeDirName {
		t.Fatalf("ResolveHome(default) = %q, want base %q", gotDefault, core.DefaultHomeDirName)
	}
}

func TestNewRuntimeOptions(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "eri-home")
	rt, err := core.New(nil, core.WithHome(home))
	if err != nil {
		t.Fatalf("core.New() unexpected error: %v", err)
	}
	if rt.HomeDir() != filepath.Clean(home) {
		t.Fatalf("HomeDir() = %q, want %q", rt.HomeDir(), filepath.Clean(home))
	}

	if _, err := core.New(core.WithHome("   ")); !errors.Is(err, core.ErrInvalidHome) {
		t.Fatalf("core.New(empty home) err = %v, want %v", err, core.ErrInvalidHome)
	}
}
