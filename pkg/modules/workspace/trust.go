package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

const scratchDirPerm os.FileMode = 0o700

// Blocking reason codes reported by WorkspaceStatus and returned workspace errors.
//
// Since #148, ReasonWorkspaceUntrusted is no longer reported as a blocking reason: trust only
// gates loading of directory rules and Skills, never file access.
const (
	ReasonWorkspaceUnbound          = "workspace_unbound"
	ReasonWorkspaceUntrusted        = "workspace_untrusted"
	ReasonWorkspaceMissing          = "workspace_missing"
	ReasonDedicatedWorkspaceMissing = "dedicated_workspace_missing"
	ReasonPathEscape                = "path_escape"
	ReasonInvalidPath               = "invalid_path"
)

// ResolvedWorkspace describes the effective, ready-on-disk working directory of a session or project.
// Source is ScopeSession (dedicated), ScopeProject, or ScopeScratch (automatic scratch directory,
// zero Binding).
type ResolvedWorkspace struct {
	Binding   Binding      `json:"binding"`
	Source    BindingScope `json:"source"`
	RootPath  string       `json:"root_path"`
	Dedicated bool         `json:"dedicated"`
}

// Status summarizes the effective working directory, directory readiness, and rule-loading trust
// state for a project or session without erroring on unbound or missing directories.
// For sessions resolving to an automatic scratch directory, Bound is false and Source is ScopeScratch.
type Status struct {
	Bound          bool         `json:"bound"`
	Source         BindingScope `json:"source,omitempty"`
	Binding        *Binding     `json:"binding,omitempty"`
	RootPath       string       `json:"root_path,omitempty"`
	Trusted        bool         `json:"trusted"`
	DirReady       bool         `json:"dir_ready"`
	Dedicated      bool         `json:"dedicated"`
	BlockingReason string       `json:"blocking_reason,omitempty"`
}

// TrustBinding grants one-time trust to an existing project or session directory binding, allowing
// the directory's rules and Skills to be loaded (#148). The bound directory must currently exist.
func (m *Manager) TrustBinding(ctx context.Context, scope BindingScope, scopeID string) (Binding, error) {
	if err := m.requireReady(); err != nil {
		return Binding{}, err
	}
	if err := validateScopeID(scope, scopeID); err != nil {
		return Binding{}, err
	}
	c := ctxOrBG(ctx)
	var updated Binding
	err := m.store.WithTx(c, func(tx *sql.Tx) error {
		b, found, err := queryBindingTx(c, tx, scope, scopeID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s %s", ErrBindingNotFound, scope, scopeID)
		}
		if err := ensureBoundDirReady(scope, b.RootPath); err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(c,
			`UPDATE local_dir_bindings SET trusted = 1, trusted_at = ?, revoked_at = NULL, updated_at = ?
			 WHERE scope_type = ? AND scope_id = ?`,
			formatTime(now), formatTime(now), string(scope), scopeID,
		); err != nil {
			return fmt.Errorf("trust workspace binding (%s %s): %w", scope, scopeID, err)
		}
		t := now
		b.Trusted = true
		b.TrustedAt = &t
		b.RevokedAt = nil
		b.UpdatedAt = now
		updated = b
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return updated.Clone(), nil
}

// RevokeTrust immediately revokes trust for an existing project or session directory binding so its
// rules and Skills stop being loaded. File access is unaffected (#148).
func (m *Manager) RevokeTrust(ctx context.Context, scope BindingScope, scopeID string) (Binding, error) {
	if err := m.requireReady(); err != nil {
		return Binding{}, err
	}
	if err := validateScopeID(scope, scopeID); err != nil {
		return Binding{}, err
	}
	c := ctxOrBG(ctx)
	var updated Binding
	err := m.store.WithTx(c, func(tx *sql.Tx) error {
		b, found, err := queryBindingTx(c, tx, scope, scopeID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s %s", ErrBindingNotFound, scope, scopeID)
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(c,
			`UPDATE local_dir_bindings SET trusted = 0, revoked_at = ?, updated_at = ?
			 WHERE scope_type = ? AND scope_id = ?`,
			formatTime(now), formatTime(now), string(scope), scopeID,
		); err != nil {
			return fmt.Errorf("revoke workspace trust (%s %s): %w", scope, scopeID, err)
		}
		r := now
		b.Trusted = false
		b.RevokedAt = &r
		b.UpdatedAt = now
		updated = b
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return updated.Clone(), nil
}

// ResolveSessionWorkspace resolves the effective, ready-on-disk working directory for sessionID:
// dedicated session directory, then project directory, then (when WithScratchRoot is configured)
// an automatically created scratch directory. Trust does not affect resolution (#148).
//
// Invariant #5 §3.2 #3 (narrowed by #148): if sessionID has a dedicated session binding record,
// resolution strictly uses that binding and NEVER falls back to the project directory, scratch
// directory, or process CWD when the dedicated directory is missing/inaccessible on disk.
// Returns store.ErrNotFound when sessionID does not exist.
func (m *Manager) ResolveSessionWorkspace(ctx context.Context, sessionID string) (ResolvedWorkspace, error) {
	if err := m.requireReady(); err != nil {
		return ResolvedWorkspace{}, err
	}
	if err := validateEntityID("session_id", sessionID); err != nil {
		return ResolvedWorkspace{}, err
	}

	c := ctxOrBG(ctx)
	var (
		binding   Binding
		found     bool
		dedicated bool
	)
	err := m.store.WithReadTx(c, func(tx *sql.Tx) error {
		projectID, sessExists, err := lookupSessionProjectIDTx(c, tx, sessionID)
		if err != nil {
			return err
		}
		if !sessExists {
			return fmt.Errorf("%w: session %s", store.ErrNotFound, sessionID)
		}

		sessBinding, hasDedicated, err := queryBindingTx(c, tx, ScopeSession, sessionID)
		if err != nil {
			return err
		}
		if hasDedicated {
			binding = sessBinding
			found = true
			dedicated = true
			return nil
		}

		if projectID == "" {
			return nil
		}

		projBinding, hasProject, err := queryBindingTx(c, tx, ScopeProject, projectID)
		if err != nil {
			return err
		}
		if hasProject {
			binding = projBinding
			found = true
			dedicated = false
		}
		return nil
	})
	if err != nil {
		return ResolvedWorkspace{}, err
	}
	if !found {
		return m.resolveScratchOrUnbound(sessionID)
	}
	return finalizeResolvedWorkspace(binding, dedicated)
}

// ResolveProjectWorkspace resolves the ready-on-disk default directory bound to projectID.
// Returns store.ErrNotFound when projectID does not exist.
func (m *Manager) ResolveProjectWorkspace(ctx context.Context, projectID string) (ResolvedWorkspace, error) {
	if err := m.requireReady(); err != nil {
		return ResolvedWorkspace{}, err
	}
	if err := validateEntityID("project_id", projectID); err != nil {
		return ResolvedWorkspace{}, err
	}

	c := ctxOrBG(ctx)
	var (
		binding Binding
		found   bool
	)
	err := m.store.WithReadTx(c, func(tx *sql.Tx) error {
		if err := ensureScopeEntityExistsTx(c, tx, ScopeProject, projectID); err != nil {
			return err
		}
		var err error
		binding, found, err = queryBindingTx(c, tx, ScopeProject, projectID)
		return err
	})
	if err != nil {
		return ResolvedWorkspace{}, err
	}
	if !found {
		return ResolvedWorkspace{}, fmt.Errorf("%w: project %s has no bound workspace", ErrWorkspaceUnbound, projectID)
	}
	return finalizeResolvedWorkspace(binding, false)
}

// InspectProjectWorkspace returns the current binding, rule-loading trust, and disk readiness status for projectID.
// Returns store.ErrNotFound when projectID does not exist.
func (m *Manager) InspectProjectWorkspace(ctx context.Context, projectID string) (Status, error) {
	if err := m.requireReady(); err != nil {
		return Status{}, err
	}
	if err := validateEntityID("project_id", projectID); err != nil {
		return Status{}, err
	}
	c := ctxOrBG(ctx)
	var (
		binding Binding
		found   bool
	)
	err := m.store.WithReadTx(c, func(tx *sql.Tx) error {
		if err := ensureScopeEntityExistsTx(c, tx, ScopeProject, projectID); err != nil {
			return err
		}
		var err error
		binding, found, err = queryBindingTx(c, tx, ScopeProject, projectID)
		return err
	})
	if err != nil {
		return Status{}, err
	}
	if !found {
		return Status{Bound: false, BlockingReason: ReasonWorkspaceUnbound}, nil
	}
	return buildWorkspaceStatus(binding, false), nil
}

// InspectSessionWorkspace returns the effective working directory, rule-loading trust, and disk readiness
// status for sessionID. If a dedicated session binding exists, it is inspected exclusively without falling
// back (#5 §3.2 #3). Unbound sessions report the scratch directory when WithScratchRoot is configured.
// Returns store.ErrNotFound when sessionID does not exist.
func (m *Manager) InspectSessionWorkspace(ctx context.Context, sessionID string) (Status, error) {
	if err := m.requireReady(); err != nil {
		return Status{}, err
	}
	if err := validateEntityID("session_id", sessionID); err != nil {
		return Status{}, err
	}
	c := ctxOrBG(ctx)
	var (
		binding   Binding
		found     bool
		dedicated bool
	)
	err := m.store.WithReadTx(c, func(tx *sql.Tx) error {
		projectID, sessExists, err := lookupSessionProjectIDTx(c, tx, sessionID)
		if err != nil {
			return err
		}
		if !sessExists {
			return fmt.Errorf("%w: session %s", store.ErrNotFound, sessionID)
		}
		sessBinding, hasDedicated, err := queryBindingTx(c, tx, ScopeSession, sessionID)
		if err != nil {
			return err
		}
		if hasDedicated {
			binding = sessBinding
			found = true
			dedicated = true
			return nil
		}
		if projectID == "" {
			return nil
		}
		projBinding, hasProject, err := queryBindingTx(c, tx, ScopeProject, projectID)
		if err != nil {
			return err
		}
		if hasProject {
			binding = projBinding
			found = true
			dedicated = false
		}
		return nil
	})
	if err != nil {
		return Status{}, err
	}
	if !found {
		if dir, ok := m.scratchDir(sessionID); ok {
			info, statErr := os.Stat(dir)
			return Status{
				Bound:    false,
				Source:   ScopeScratch,
				RootPath: dir,
				Trusted:  true,
				DirReady: statErr == nil && info.IsDir(),
			}, nil
		}
		return Status{Bound: false, BlockingReason: ReasonWorkspaceUnbound}, nil
	}
	return buildWorkspaceStatus(binding, dedicated), nil
}

func (m *Manager) resolveTargetWorkspace(ctx context.Context, sessionID, projectID string) (ResolvedWorkspace, error) {
	if sessionID != "" {
		if err := validateEntityID("session_id", sessionID); err != nil {
			return ResolvedWorkspace{}, err
		}
		if projectID != "" {
			if err := validateEntityID("project_id", projectID); err != nil {
				return ResolvedWorkspace{}, err
			}
		}

		c := ctxOrBG(ctx)
		var (
			binding   Binding
			found     bool
			dedicated bool
		)
		err := m.store.WithReadTx(c, func(tx *sql.Tx) error {
			if projectID != "" {
				if err := ensureScopeEntityExistsTx(c, tx, ScopeProject, projectID); err != nil {
					return err
				}
			}
			sessProjID, exists, err := lookupSessionProjectIDTx(c, tx, sessionID)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("%w: session %s", store.ErrNotFound, sessionID)
			}
			if projectID != "" && sessProjID != projectID {
				return fmt.Errorf("%w: session %s does not belong to project %s", ErrInvalidInput, sessionID, projectID)
			}

			sessBinding, hasDedicated, err := queryBindingTx(c, tx, ScopeSession, sessionID)
			if err != nil {
				return err
			}
			if hasDedicated {
				binding = sessBinding
				found = true
				dedicated = true
				return nil
			}
			if sessProjID == "" {
				return nil
			}

			projBinding, hasProject, err := queryBindingTx(c, tx, ScopeProject, sessProjID)
			if err != nil {
				return err
			}
			if hasProject {
				binding = projBinding
				found = true
				dedicated = false
			}
			return nil
		})
		if err != nil {
			return ResolvedWorkspace{}, err
		}
		if !found {
			return m.resolveScratchOrUnbound(sessionID)
		}
		return finalizeResolvedWorkspace(binding, dedicated)
	}
	if projectID != "" {
		return m.ResolveProjectWorkspace(ctx, projectID)
	}
	return ResolvedWorkspace{}, fmt.Errorf("%w: session_id or project_id is required", ErrInvalidInput)
}

// scratchDir returns the scratch working directory path for sessionID when scratch support is
// configured and sessionID is a safe single path segment.
func (m *Manager) scratchDir(sessionID string) (string, bool) {
	if m == nil || m.scratchRoot == "" {
		return "", false
	}
	if sessionID == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\:`) {
		return "", false
	}
	return filepath.Join(m.scratchRoot, sessionID), true
}

// resolveScratchOrUnbound lazily creates and returns the scratch working directory for sessionID,
// or ErrWorkspaceUnbound when scratch support is not configured.
func (m *Manager) resolveScratchOrUnbound(sessionID string) (ResolvedWorkspace, error) {
	dir, ok := m.scratchDir(sessionID)
	if !ok {
		return ResolvedWorkspace{}, fmt.Errorf("%w: session %s has no bound workspace", ErrWorkspaceUnbound, sessionID)
	}
	if err := os.MkdirAll(dir, scratchDirPerm); err != nil {
		return ResolvedWorkspace{}, fmt.Errorf("%w: create scratch directory %s: %w", ErrWorkspaceMissing, dir, err)
	}
	if err := ensureBoundDirReady(ScopeScratch, dir); err != nil {
		return ResolvedWorkspace{}, err
	}
	return ResolvedWorkspace{Source: ScopeScratch, RootPath: dir}, nil
}

// finalizeResolvedWorkspace verifies the bound directory is ready on disk. Trust is intentionally
// not checked: since #148 trust only gates loading of directory rules and Skills.
func finalizeResolvedWorkspace(binding Binding, dedicated bool) (ResolvedWorkspace, error) {
	if err := ensureBoundDirReady(binding.Scope, binding.RootPath); err != nil {
		return ResolvedWorkspace{}, err
	}
	cp := binding.Clone()
	return ResolvedWorkspace{
		Binding:   cp,
		Source:    cp.Scope,
		RootPath:  cp.RootPath,
		Dedicated: dedicated,
	}, nil
}

func buildWorkspaceStatus(binding Binding, dedicated bool) Status {
	cp := binding.Clone()
	dirReady := ensureBoundDirReady(cp.Scope, cp.RootPath) == nil
	reason := ""
	switch {
	case !dirReady && dedicated:
		reason = ReasonDedicatedWorkspaceMissing
	case !dirReady:
		reason = ReasonWorkspaceMissing
	}
	return Status{
		Bound:          true,
		Source:         cp.Scope,
		Binding:        &cp,
		RootPath:       cp.RootPath,
		Trusted:        cp.Trusted,
		DirReady:       dirReady,
		Dedicated:      dedicated,
		BlockingReason: reason,
	}
}

func ensureBoundDirReady(scope BindingScope, rootPath string) error {
	info, err := os.Stat(rootPath)
	if err != nil {
		return wrapWorkspaceMissing(scope, rootPath, err)
	}
	if !info.IsDir() {
		return wrapWorkspaceMissing(scope, rootPath, errors.New("not a directory"))
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return wrapWorkspaceMissing(scope, rootPath, err)
	}
	_ = root.Close()
	return nil
}

func wrapWorkspaceMissing(scope BindingScope, rootPath string, cause error) error {
	if scope == ScopeSession {
		return fmt.Errorf("%w: %s: %w", ErrDedicatedWorkspaceMissing, rootPath, cause)
	}
	return fmt.Errorf("%w: %s: %w", ErrWorkspaceMissing, rootPath, cause)
}

func lookupSessionProjectIDTx(ctx context.Context, tx *sql.Tx, sessionID string) (string, bool, error) {
	var projID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, sessionID).Scan(&projID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("lookup session %s: %w", sessionID, err)
	}
	return projID.String, true, nil
}
