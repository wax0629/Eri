// Package core implements the minimal, headless Eri Agent microkernel runtime.
// It owns the main loop, option-based module wiring, and core lifecycle contracts
// without depending on any pkg/ext/* or internal/* packages.
package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// EnvHome overrides the default ~/.eri runtime directory when no explicit --home is passed.
	EnvHome = "ERI_HOME"
	// DefaultHomeDirName is the default directory under the user's home directory.
	DefaultHomeDirName = ".eri"
)

// ErrInvalidHome indicates that the resolved runtime home path is invalid.
var ErrInvalidHome = errors.New("invalid eri home directory")

// Config holds the core runtime configuration assembled via functional Options.
type Config struct {
	HomeDir string
}

// Option configures a core Runtime during construction.
// Extension packages in pkg/ext/* export their own Option constructors to attach
// capabilities without introducing reverse dependencies from pkg/core.
type Option func(*Config) error

// WithHome sets an explicit runtime home directory (highest precedence).
func WithHome(dir string) Option {
	return func(c *Config) error {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return fmt.Errorf("%w: empty path", ErrInvalidHome)
		}
		c.HomeDir = trimmed
		return nil
	}
}

// ResolveHome resolves the runtime directory using precedence:
// explicit flag > $ERI_HOME > ~/.eri.
func ResolveHome(explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return filepath.Clean(trimmed), nil
	}
	if envVal := strings.TrimSpace(os.Getenv(EnvHome)); envVal != "" {
		return filepath.Clean(envVal), nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidHome, err)
	}
	return filepath.Join(userHome, DefaultHomeDirName), nil
}

// Runtime is the minimal headless Eri microkernel instance.
type Runtime struct {
	homeDir string
}

// New constructs a core Runtime with the provided functional options.
func New(opts ...Option) (*Runtime, error) {
	cfg := &Config{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}

	homeDir, err := ResolveHome(cfg.HomeDir)
	if err != nil {
		return nil, err
	}
	return &Runtime{homeDir: homeDir}, nil
}

// HomeDir returns the resolved runtime home directory.
func (r *Runtime) HomeDir() string {
	return r.homeDir
}
