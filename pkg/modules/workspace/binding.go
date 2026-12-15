package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// DefaultMaxReadBytes is the default maximum file size read into memory for ReadFile and EditFile (10 MiB).
	DefaultMaxReadBytes int64 = 10 << 20
	// DefaultMaxWriteBytes is the default maximum content size accepted by WriteFile and EditFile (10 MiB).
	DefaultMaxWriteBytes int64 = 10 << 20
	// DefaultReadLineLimit is the default line count returned by ReadFile when Limit is 0.
	DefaultReadLineLimit = 500
	// DefaultReadMaxBytes is the default maximum text bytes returned in one ReadFile response (256 KiB).
	DefaultReadMaxBytes = 256 << 10
	// DefaultListDirLimit is the default maximum entry count returned by ListDir when MaxEntries is 0.
	DefaultListDirLimit = 1000

	fixedRFC3339NanoUTC = "2006-01-02T15:04:05.000000000Z"

	bindingCols = `scope_type, scope_id, project_id, session_id, root_path, trusted, trusted_at, revoked_at, created_at, updated_at`
)

// BindingScope identifies whether a local directory binding applies to a project default
// directory or a session-specific dedicated directory/worktree.
type BindingScope string

const (
	// ScopeProject represents a project's default local directory binding.
	ScopeProject BindingScope = "project"
	// ScopeSession represents a session's dedicated local directory or worktree binding.
	ScopeSession BindingScope = "session"
	// ScopeScratch identifies an automatic per-session scratch working directory used when neither
	// the session nor its project has a bound directory (#148). It is only reported as a resolution
	// Source and is never persisted in local_dir_bindings.
	ScopeScratch BindingScope = "scratch"
)

// IsValid reports whether s is a supported persisted BindingScope (project or session).
func (s BindingScope) IsValid() bool {
	return s == ScopeProject || s == ScopeSession
}

// Binding represents a persisted row in local_dir_bindings (local state.db only, never synced).
type Binding struct {
	Scope     BindingScope `json:"scope"`
	ScopeID   string       `json:"scope_id"`
	ProjectID string       `json:"project_id,omitempty"`
	SessionID string       `json:"session_id,omitempty"`
	RootPath  string       `json:"root_path"`
	Trusted   bool         `json:"trusted"`
	TrustedAt *time.Time   `json:"trusted_at,omitempty"`
	RevokedAt *time.Time   `json:"revoked_at,omitempty"`
	CreatedAt time.Time    `json:"created_at"`
	UpdatedAt time.Time    `json:"updated_at"`
}

// Clone returns a deep copy of b with independent timestamp pointers.
func (b Binding) Clone() Binding {
	cp := b
	if b.TrustedAt != nil {
		t := *b.TrustedAt
		cp.TrustedAt = &t
	}
	if b.RevokedAt != nil {
		t := *b.RevokedAt
		cp.RevokedAt = &t
	}
	return cp
}

type bindConfig struct {
	trusted *bool
}

// BindOption customizes BindProjectDir and BindSessionDir behavior.
type BindOption func(*bindConfig)

// WithTrusted explicitly grants (true) or revokes/clears (false) trust atomically during binding.
func WithTrusted(trusted bool) BindOption {
	return func(cfg *bindConfig) {
		v := trusted
		cfg.trusted = &v
	}
}

type managerConfig struct {
	ignoredNames     []string
	maxReadBytes     int64
	maxWriteBytes    int64
	defaultReadLimit int
	defaultReadBytes int
	scratchRoot      string
	userHomeDir      string
}

// ManagerOption configures a workspace Manager instance.
type ManagerOption func(*managerConfig) error

// WithScratchRoot enables automatic per-session scratch working directories at
// <dir>/<session_id> for sessions whose session and project have no bound directory (#148).
// dir must be an absolute path; scratch directories are created lazily on first use.
func WithScratchRoot(dir string) ManagerOption {
	return func(cfg *managerConfig) error {
		cleaned, err := cleanAbsConfigDir("scratch root", dir)
		if err != nil {
			return err
		}
		cfg.scratchRoot = cleaned
		return nil
	}
}

// WithUserHomeDir overrides the directory used to expand "~" in tool file paths
// (default: os.UserHomeDir). dir must be an absolute path.
func WithUserHomeDir(dir string) ManagerOption {
	return func(cfg *managerConfig) error {
		cleaned, err := cleanAbsConfigDir("user home dir", dir)
		if err != nil {
			return err
		}
		cfg.userHomeDir = cleaned
		return nil
	}
}

func cleanAbsConfigDir(field, dir string) (string, error) {
	if strings.TrimSpace(dir) == "" || strings.ContainsRune(dir, '\x00') {
		return "", fmt.Errorf("%w: %s must be a non-empty path", ErrInvalidConfig, field)
	}
	cleaned := filepath.Clean(dir)
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: %s %q must be an absolute path", ErrInvalidConfig, field, dir)
	}
	return cleaned, nil
}

// WithIgnoredNames overrides the default entry names ignored by ListDir (default: ".git").
func WithIgnoredNames(names ...string) ManagerOption {
	copied := make([]string, 0, len(names))
	for _, n := range names {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			copied = append(copied, trimmed)
		}
	}
	return func(cfg *managerConfig) error {
		cfg.ignoredNames = copied
		return nil
	}
}

// WithMaxReadBytes sets the maximum on-disk file size read by ReadFile and EditFile.
func WithMaxReadBytes(n int64) ManagerOption {
	return func(cfg *managerConfig) error {
		if n <= 0 || n == math.MaxInt64 {
			return fmt.Errorf("%w: max read bytes must be in [1, %d], got %d", ErrInvalidConfig, int64(math.MaxInt64-1), n)
		}
		cfg.maxReadBytes = n
		return nil
	}
}

// WithMaxWriteBytes sets the maximum file size written by WriteFile and EditFile.
func WithMaxWriteBytes(n int64) ManagerOption {
	return func(cfg *managerConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: max write bytes must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.maxWriteBytes = n
		return nil
	}
}

// WithDefaultReadLineLimit sets the default line limit used by ReadFile when Limit <= 0.
func WithDefaultReadLineLimit(n int) ManagerOption {
	return func(cfg *managerConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: default read line limit must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.defaultReadLimit = n
		return nil
	}
}

// WithDefaultReadMaxBytes sets the default byte budget used by ReadFile when MaxBytes <= 0.
func WithDefaultReadMaxBytes(n int) ManagerOption {
	return func(cfg *managerConfig) error {
		if n <= 0 {
			return fmt.Errorf("%w: default read max bytes must be > 0, got %d", ErrInvalidConfig, n)
		}
		cfg.defaultReadBytes = n
		return nil
	}
}

// Manager coordinates local directory bindings, session working-directory resolution
// (dedicated session directory > project directory > scratch directory), trust records that gate
// loading of directory rules and Skills, filesystem operations, and optimistic version-locked
// writes/edits.
//
// Following #148 (aligned with pi), trust never gates file access: tool file paths may be relative
// to the session working directory, absolute, or "~"-prefixed, without a workspace fence.
// Path-level write locks are shared process-wide by canonical target path so multiple Manager
// instances within the same process serialize writes to the same file.
type Manager struct {
	store            *store.Store
	ignoredNames     map[string]struct{}
	maxReadBytes     int64
	maxWriteBytes    int64
	defaultReadLimit int
	defaultReadBytes int
	scratchRoot      string
	userHomeDir      string
}

// NewManager constructs a concurrency-safe workspace Manager backed by st.
// For writable stores, workspace SQLite migrations are idempotently registered during construction.
func NewManager(st *store.Store, opts ...ManagerOption) (*Manager, error) {
	if st == nil {
		return nil, fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}
	cfg := managerConfig{
		ignoredNames:     []string{".git"},
		maxReadBytes:     DefaultMaxReadBytes,
		maxWriteBytes:    DefaultMaxWriteBytes,
		defaultReadLimit: DefaultReadLineLimit,
		defaultReadBytes: DefaultReadMaxBytes,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}
	if !st.ReadOnly() {
		if err := RegisterMigrations(st); err != nil {
			return nil, fmt.Errorf("register workspace migrations: %w", err)
		}
	}
	ignored := make(map[string]struct{}, len(cfg.ignoredNames))
	for _, name := range cfg.ignoredNames {
		ignored[name] = struct{}{}
	}
	return &Manager{
		store:            st,
		ignoredNames:     ignored,
		maxReadBytes:     cfg.maxReadBytes,
		maxWriteBytes:    cfg.maxWriteBytes,
		defaultReadLimit: cfg.defaultReadLimit,
		defaultReadBytes: cfg.defaultReadBytes,
		scratchRoot:      cfg.scratchRoot,
		userHomeDir:      cfg.userHomeDir,
	}, nil
}

// BindProjectDir binds (or re-binds) a project's default local directory.
// Re-binding to a different path resets trust unless WithTrusted(true) is explicitly passed.
func (m *Manager) BindProjectDir(ctx context.Context, projectID, rootPath string, opts ...BindOption) (Binding, error) {
	return m.bindDir(ctx, ScopeProject, projectID, rootPath, opts...)
}

// UnbindProjectDir removes a project's local directory binding, returning ErrBindingNotFound when absent.
func (m *Manager) UnbindProjectDir(ctx context.Context, projectID string) error {
	return m.unbindDir(ctx, ScopeProject, projectID)
}

// GetProjectBinding loads a project's local directory binding, returning ErrBindingNotFound when absent.
func (m *Manager) GetProjectBinding(ctx context.Context, projectID string) (Binding, error) {
	return m.getBinding(ctx, ScopeProject, projectID)
}

// BindSessionDir binds (or re-binds) a session's dedicated local directory or worktree.
// Re-binding to a different path resets trust unless WithTrusted(true) is explicitly passed.
func (m *Manager) BindSessionDir(ctx context.Context, sessionID, rootPath string, opts ...BindOption) (Binding, error) {
	return m.bindDir(ctx, ScopeSession, sessionID, rootPath, opts...)
}

// UnbindSessionDir removes a session's dedicated local directory binding, returning ErrBindingNotFound when absent.
func (m *Manager) UnbindSessionDir(ctx context.Context, sessionID string) error {
	return m.unbindDir(ctx, ScopeSession, sessionID)
}

// GetSessionBinding loads a session's dedicated local directory binding, returning ErrBindingNotFound when absent.
func (m *Manager) GetSessionBinding(ctx context.Context, sessionID string) (Binding, error) {
	return m.getBinding(ctx, ScopeSession, sessionID)
}

func (m *Manager) bindDir(ctx context.Context, scope BindingScope, scopeID, rootPath string, opts ...BindOption) (Binding, error) {
	if err := m.requireReady(); err != nil {
		return Binding{}, err
	}
	if err := validateScopeID(scope, scopeID); err != nil {
		return Binding{}, err
	}
	cleanRoot, err := validateRootDirPath(rootPath)
	if err != nil {
		return Binding{}, err
	}
	var cfg bindConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	c := ctxOrBG(ctx)
	var result Binding
	err = m.store.WithTx(c, func(tx *sql.Tx) error {
		if err := ensureScopeEntityExistsTx(c, tx, scope, scopeID); err != nil {
			return err
		}
		existing, found, err := queryBindingTx(c, tx, scope, scopeID)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		createdAt := now
		if found {
			createdAt = existing.CreatedAt
		}
		trusted, trustedAt, revokedAt := resolveBindTrustState(existing, found, cleanRoot, cfg.trusted, now)

		var projID, sessID sql.NullString
		if scope == ScopeProject {
			projID = sql.NullString{String: scopeID, Valid: true}
		} else {
			sessID = sql.NullString{String: scopeID, Valid: true}
		}

		const upsertSQL = `
			INSERT INTO local_dir_bindings (
				scope_type, scope_id, project_id, session_id, root_path,
				trusted, trusted_at, revoked_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(scope_type, scope_id) DO UPDATE SET
				root_path  = excluded.root_path,
				trusted    = excluded.trusted,
				trusted_at = excluded.trusted_at,
				revoked_at = excluded.revoked_at,
				updated_at = excluded.updated_at`
		if _, err := tx.ExecContext(c, upsertSQL,
			string(scope), scopeID, projID, sessID, cleanRoot,
			boolToInt(trusted), formatNullTime(trustedAt), formatNullTime(revokedAt),
			formatTime(createdAt), formatTime(now),
		); err != nil {
			return fmt.Errorf("upsert workspace binding (%s %s): %w", scope, scopeID, err)
		}

		result = Binding{
			Scope:     scope,
			ScopeID:   scopeID,
			ProjectID: projID.String,
			SessionID: sessID.String,
			RootPath:  cleanRoot,
			Trusted:   trusted,
			TrustedAt: trustedAt,
			RevokedAt: revokedAt,
			CreatedAt: createdAt,
			UpdatedAt: now,
		}
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return result.Clone(), nil
}

func resolveBindTrustState(existing Binding, found bool, newRoot string, explicitTrust *bool, now time.Time) (bool, *time.Time, *time.Time) {
	if explicitTrust != nil {
		if *explicitTrust {
			t := now
			return true, &t, nil
		}
		if found && existing.RootPath == newRoot && existing.Trusted {
			r := now
			return false, cloneTimePtr(existing.TrustedAt), &r
		}
		if found && existing.RootPath == newRoot {
			return false, cloneTimePtr(existing.TrustedAt), cloneTimePtr(existing.RevokedAt)
		}
		return false, nil, nil
	}
	if found && existing.RootPath == newRoot {
		return existing.Trusted, cloneTimePtr(existing.TrustedAt), cloneTimePtr(existing.RevokedAt)
	}
	// New binding or switched root_path always starts untrusted unless explicitly trusted.
	return false, nil, nil
}

func (m *Manager) unbindDir(ctx context.Context, scope BindingScope, scopeID string) error {
	if err := m.requireReady(); err != nil {
		return err
	}
	if err := validateScopeID(scope, scopeID); err != nil {
		return err
	}
	c := ctxOrBG(ctx)
	return m.store.WithTx(c, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(c, `DELETE FROM local_dir_bindings WHERE scope_type = ? AND scope_id = ?`, string(scope), scopeID)
		if err != nil {
			return fmt.Errorf("delete workspace binding (%s %s): %w", scope, scopeID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: %s %s", ErrBindingNotFound, scope, scopeID)
		}
		return nil
	})
}

func (m *Manager) getBinding(ctx context.Context, scope BindingScope, scopeID string) (Binding, error) {
	if err := m.requireReady(); err != nil {
		return Binding{}, err
	}
	if err := validateScopeID(scope, scopeID); err != nil {
		return Binding{}, err
	}
	c := ctxOrBG(ctx)
	var b Binding
	err := m.store.WithReadTx(c, func(tx *sql.Tx) error {
		got, found, err := queryBindingTx(c, tx, scope, scopeID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s %s", ErrBindingNotFound, scope, scopeID)
		}
		b = got
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return b.Clone(), nil
}

func (m *Manager) requireReady() error {
	if m == nil || m.store == nil {
		return fmt.Errorf("%w: workspace manager is nil", ErrInvalidConfig)
	}
	return nil
}

func validateScopeID(scope BindingScope, scopeID string) error {
	if !scope.IsValid() {
		return fmt.Errorf("%w: invalid binding scope %q", ErrInvalidInput, scope)
	}
	if err := validateEntityID(string(scope)+"_id", scopeID); err != nil {
		return err
	}
	return nil
}

func validateEntityID(field, id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed != id || strings.ContainsAny(id, " \t\r\n\x00") {
		return fmt.Errorf("%w: invalid %s %q", ErrInvalidInput, field, id)
	}
	return nil
}

func validateRootDirPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("%w: root_path must be a non-empty local directory path", ErrInvalidInput)
	}
	cleaned := filepath.Clean(raw)
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: root_path %q must be an absolute path", ErrInvalidInput, raw)
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrWorkspaceMissing, cleaned, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s is not a directory", ErrNotDirectory, cleaned)
	}
	return cleaned, nil
}

func ensureScopeEntityExistsTx(ctx context.Context, tx *sql.Tx, scope BindingScope, scopeID string) error {
	var query string
	if scope == ScopeProject {
		query = `SELECT 1 FROM projects WHERE id = ?`
	} else {
		query = `SELECT 1 FROM sessions WHERE id = ?`
	}
	var marker int
	if err := tx.QueryRowContext(ctx, query, scopeID).Scan(&marker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s %s", store.ErrNotFound, scope, scopeID)
		}
		return fmt.Errorf("check %s %s: %w", scope, scopeID, err)
	}
	return nil
}

func queryBindingTx(ctx context.Context, tx *sql.Tx, scope BindingScope, scopeID string) (Binding, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+bindingCols+` FROM local_dir_bindings WHERE scope_type = ? AND scope_id = ?`,
		string(scope), scopeID,
	)
	b, err := scanBinding(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Binding{}, false, nil
		}
		return Binding{}, false, err
	}
	return b, true, nil
}

type rowScanner interface{ Scan(dest ...any) error }

func scanBinding(s rowScanner) (Binding, error) {
	var (
		b                      Binding
		scopeRaw               string
		projID, sessID         sql.NullString
		trustedInt             int
		trustedRaw, revokedRaw sql.NullString
		createdRaw, updatedRaw string
		err                    error
	)
	if err := s.Scan(
		&scopeRaw, &b.ScopeID, &projID, &sessID, &b.RootPath,
		&trustedInt, &trustedRaw, &revokedRaw, &createdRaw, &updatedRaw,
	); err != nil {
		return Binding{}, err
	}
	b.Scope = BindingScope(scopeRaw)
	b.ProjectID = projID.String
	b.SessionID = sessID.String
	b.Trusted = trustedInt == 1
	if b.TrustedAt, err = parseNullTime(trustedRaw); err != nil {
		return Binding{}, err
	}
	if b.RevokedAt, err = parseNullTime(revokedRaw); err != nil {
		return Binding{}, err
	}
	if b.CreatedAt, err = parseTime(createdRaw); err != nil {
		return Binding{}, err
	}
	if b.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return Binding{}, err
	}
	return b, nil
}

func ctxOrBG(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func formatTime(t time.Time) string {
	return t.UTC().Format(fixedRFC3339NanoUTC)
}

func formatNullTime(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}

func parseTime(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q: %w", raw, err)
	}
	return t.UTC(), nil
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}
