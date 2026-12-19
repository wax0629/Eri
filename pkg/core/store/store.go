package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	_ "modernc.org/sqlite" // Register pure-Go SQLite database/sql driver.
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	defaultBusyTimeout  = 5 * time.Second
	defaultMaxOpenConns = 4
	privateDirPerm      = 0o700
	fixedRFC3339NanoUTC = "2006-01-02T15:04:05.000000000Z"
)

// ForkHook runs inside Store.ForkSession's SQLite write transaction after the child session
// and messages with seq <= UpToSeq have been inserted. Returning an error rolls back the entire fork.
type ForkHook func(ctx context.Context, tx *sql.Tx, ev ForkSessionEvent) error

type openOptions struct {
	busyTimeout  time.Duration
	maxOpenConns int
	migrations   []struct {
		namespace string
		sqls      []string
	}
	forkHooks []ForkHook
}

// Option configures Store behavior during Open.
type Option func(*openOptions) error

// WithBusyTimeout sets SQLite's per-connection busy_timeout pragma.
func WithBusyTimeout(d time.Duration) Option {
	return func(o *openOptions) error {
		if d <= 0 {
			return fmt.Errorf("%w: busy timeout must be positive", ErrInvalidInput)
		}
		o.busyTimeout = d
		return nil
	}
}

// WithMaxOpenConns sets the maximum number of pooled SQLite connections.
func WithMaxOpenConns(n int) Option {
	return func(o *openOptions) error {
		if n < 1 {
			return fmt.Errorf("%w: max open conns must be >= 1", ErrInvalidInput)
		}
		o.maxOpenConns = n
		return nil
	}
}

// WithMigration queues an extension namespace migration to run during Open.
func WithMigration(namespace string, sqls []string) Option {
	return func(o *openOptions) error {
		cp := append([]string(nil), sqls...)
		o.migrations = append(o.migrations, struct {
			namespace string
			sqls      []string
		}{namespace: namespace, sqls: cp})
		return nil
	}
}

// WithForkHook registers a ForkHook executed inside Store.ForkSession's SQLite write transaction.
func WithForkHook(fn ForkHook) Option {
	return func(o *openOptions) error {
		if fn == nil {
			return fmt.Errorf("%w: nil fork hook", ErrInvalidInput)
		}
		o.forkHooks = append(o.forkHooks, fn)
		return nil
	}
}

type forkHookEntry struct {
	id uint64
	fn ForkHook
}

// Store owns the pure-Go SQLite WAL pool, core 6-table schema, transactions, and extension migrations.
type Store struct {
	db                            *sql.DB
	path                          string
	readOnly                      bool
	legacySessionsNoThinkingLevel bool
	writeSem                      chan struct{}
	forkHooksMu                   sync.RWMutex
	nextForkHookID                uint64
	forkHooks                     []forkHookEntry
	closed                        atomic.Bool
}

// OpenReadOnly opens an existing SQLite database in strict read-only mode (?mode=ro and
// PRAGMA query_only=ON) without creating directories, switching journal mode, or running migrations.
func OpenReadOnly(path string, opts ...Option) (*Store, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty database path", ErrInvalidInput)
	}
	cfg := openOptions{busyTimeout: defaultBusyTimeout, maxOpenConns: defaultMaxOpenConns}
	for _, opt := range opts {
		if opt != nil {
			if err := opt(&cfg); err != nil {
				return nil, err
			}
		}
	}
	if len(cfg.migrations) > 0 {
		return nil, fmt.Errorf("%w: migrations are not allowed on read-only store", ErrReadOnly)
	}
	if len(cfg.forkHooks) > 0 {
		return nil, fmt.Errorf("%w: fork hooks are not allowed on read-only store", ErrReadOnly)
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return nil, fmt.Errorf("%w: resolve path: %w", ErrInvalidInput, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("stat database %s: %w", absPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: database path %s is a directory", ErrInvalidInput, absPath)
	}
	ctx := context.Background()
	db, err := openReadOnlySQLite(ctx, absPath, cfg.busyTimeout, cfg.maxOpenConns, false)
	if err != nil && isSQLiteReadOnlyOpenErr(err) {
		// On read-only directories where SQLite WAL cannot create/map a -shm file,
		// fall back to immutable=1 (safe because no writer can mutate a read-only dir).
		db, err = openReadOnlySQLite(ctx, absPath, cfg.busyTimeout, cfg.maxOpenConns, true)
	}
	if err != nil {
		return nil, err
	}
	legacyNoThinking, err := readOnlySessionsMissingThinkingLevel(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{
		db:                            db,
		path:                          absPath,
		readOnly:                      true,
		legacySessionsNoThinkingLevel: legacyNoThinking,
		writeSem:                      make(chan struct{}, 1),
	}, nil
}

func readOnlySessionsMissingThinkingLevel(ctx context.Context, db *sql.DB) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(sessions)`)
	if err != nil {
		return false, fmt.Errorf("inspect sessions schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	hasTable := false
	for rows.Next() {
		hasTable = true
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, fmt.Errorf("scan sessions schema: %w", err)
		}
		if name == "thinking_level" {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate sessions schema: %w", err)
	}
	return hasTable, nil
}

func openReadOnlySQLite(ctx context.Context, absPath string, busyTimeout time.Duration, maxOpenConns int, immutable bool) (*sql.DB, error) {
	db, err := sql.Open("sqlite", buildSQLiteReadOnlyDSN(absPath, busyTimeout, immutable))
	if err != nil {
		return nil, fmt.Errorf("open read-only sqlite: %w", err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	if err := initReadOnlyPragmas(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func isSQLiteReadOnlyOpenErr(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	code := se.Code()
	return code == sqlite3.SQLITE_READONLY ||
		code == sqlite3.SQLITE_READONLY_DIRECTORY ||
		code == sqlite3.SQLITE_READONLY_CANTINIT ||
		code == sqlite3.SQLITE_CANTOPEN
}

// ReadOnly reports whether the Store was opened via OpenReadOnly.
func (s *Store) ReadOnly() bool {
	if s == nil {
		return false
	}
	return s.readOnly
}

// Open initializes a SQLite WAL database at path, enforces pragmas, runs core migrations,
// and applies any configured extension migrations.
func Open(path string, opts ...Option) (*Store, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty database path", ErrInvalidInput)
	}
	cfg := openOptions{busyTimeout: defaultBusyTimeout, maxOpenConns: defaultMaxOpenConns}
	for _, opt := range opts {
		if opt != nil {
			if err := opt(&cfg); err != nil {
				return nil, err
			}
		}
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return nil, fmt.Errorf("%w: resolve path: %w", ErrInvalidInput, err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), privateDirPerm); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	db, err := sql.Open("sqlite", buildSQLiteDSN(absPath, cfg.busyTimeout))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(cfg.maxOpenConns)
	db.SetMaxIdleConns(cfg.maxOpenConns)

	ctx := context.Background()
	if err := initPragmas(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	initialForkHooks := make([]forkHookEntry, 0, len(cfg.forkHooks))
	for i, fn := range cfg.forkHooks {
		initialForkHooks = append(initialForkHooks, forkHookEntry{id: uint64(i + 1), fn: fn})
	}
	s := &Store{
		db:             db,
		path:           absPath,
		writeSem:       make(chan struct{}, 1),
		nextForkHookID: uint64(len(initialForkHooks)),
		forkHooks:      initialForkHooks,
	}
	if err := s.applyMigrations(ctx, coreMigrationNamespace, coreMigrations); err != nil {
		_ = s.Close()
		return nil, err
	}
	for _, m := range cfg.migrations {
		if err := s.RegisterMigration(m.namespace, m.sqls); err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	return s, nil
}

func buildSQLiteDSN(absPath string, busyTimeout time.Duration) string {
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", max(busyTimeout.Milliseconds(), 1)))
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Set("_txlock", "immediate")
	return buildFileURI(absPath, q)
}

func buildSQLiteReadOnlyDSN(absPath string, busyTimeout time.Duration, immutable bool) string {
	q := url.Values{}
	q.Set("mode", "ro")
	if immutable {
		q.Set("immutable", "1")
	}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", max(busyTimeout.Milliseconds(), 1)))
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "query_only(1)")
	return buildFileURI(absPath, q)
}

func buildFileURI(absPath string, q url.Values) string {
	slash := filepath.ToSlash(absPath)
	if len(slash) >= 2 && slash[1] == ':' {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash, RawQuery: q.Encode()}).String()
}

func initReadOnlyPragmas(ctx context.Context, db *sql.DB) error {
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping read-only sqlite: %w", err)
	}
	var qo int
	if err := db.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); err != nil || qo != 1 {
		return fmt.Errorf("verify query_only=%d: %w", qo, err)
	}
	return nil
}

func initPragmas(ctx context.Context, db *sql.DB) error {
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping sqlite: %w", err)
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL;").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("enable sqlite WAL (mode=%q): %w", mode, err)
	}
	var fk int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil || fk != 1 {
		return fmt.Errorf("verify foreign_keys=%d: %w", fk, err)
	}
	return nil
}

// Close closes the database pool; calling Close more than once is a no-op.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	if s.writeSem != nil {
		s.writeSem <- struct{}{}
		defer func() { <-s.writeSem }()
	}
	if s.closed.Swap(true) || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Path returns the resolved filesystem path of the SQLite database.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// DB returns the underlying *sql.DB handle for controlled extension queries, or nil if closed.
func (s *Store) DB() *sql.DB {
	if s == nil || s.closed.Load() {
		return nil
	}
	return s.db
}

// WithTx executes fn inside a serialized immediate write transaction, rolling back on error or panic.
func (s *Store) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	if fn == nil {
		return fmt.Errorf("%w: nil transaction callback", ErrInvalidInput)
	}
	ctx = ctxOrBG(ctx)
	if err := s.acquireWriteLock(ctx); err != nil {
		return err
	}
	defer func() { <-s.writeSem }()
	if s.closed.Load() {
		return ErrClosed
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mapSQLiteErr(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return mapSQLiteErr(err)
	}
	committed = true
	return nil
}

func (s *Store) acquireWriteLock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.writeSem == nil {
		return ErrClosed
	}
	select {
	case s.writeSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.writeSem
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WithReadTx executes fn inside a concurrent read-only WAL transaction with PRAGMA query_only enforced.
func (s *Store) WithReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if fn == nil {
		return fmt.Errorf("%w: nil transaction callback", ErrInvalidInput)
	}
	ctx = ctxOrBG(ctx)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return mapSQLiteErr(err)
	}
	defer func() { _ = conn.Close() }()
	if !s.readOnly {
		// SQLite may have applied ON even if the driver reports cancellation.
		// Install the reset first and never pool a connection we cannot reset.
		defer func() {
			if _, err := conn.ExecContext(context.Background(), "PRAGMA query_only = OFF;"); err != nil {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
			return mapSQLiteErr(err)
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return mapSQLiteErr(err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

// RegisterForkHook appends a ForkHook executed inside subsequent Store.ForkSession write transactions
// and returns an idempotent unregister function that removes only this registration.
func (s *Store) RegisterForkHook(fn ForkHook) (func(), error) {
	if s == nil || s.closed.Load() {
		return nil, ErrClosed
	}
	if s.readOnly {
		return nil, ErrReadOnly
	}
	if fn == nil {
		return nil, fmt.Errorf("%w: nil fork hook", ErrInvalidInput)
	}
	s.forkHooksMu.Lock()
	defer s.forkHooksMu.Unlock()
	if s.closed.Load() {
		return nil, ErrClosed
	}
	s.nextForkHookID++
	hookID := s.nextForkHookID
	s.forkHooks = append(s.forkHooks, forkHookEntry{id: hookID, fn: fn})

	var once sync.Once
	unregister := func() {
		once.Do(func() {
			s.forkHooksMu.Lock()
			defer s.forkHooksMu.Unlock()
			for i := range s.forkHooks {
				if s.forkHooks[i].id == hookID {
					s.forkHooks = slices.Delete(s.forkHooks, i, i+1)
					return
				}
			}
		})
	}
	return unregister, nil
}

func (s *Store) snapshotForkHooks() []ForkHook {
	if s == nil {
		return nil
	}
	s.forkHooksMu.RLock()
	defer s.forkHooksMu.RUnlock()
	if len(s.forkHooks) == 0 {
		return nil
	}
	out := make([]ForkHook, len(s.forkHooks))
	for i, entry := range s.forkHooks {
		out[i] = entry.fn
	}
	return out
}

// RegisterMigration idempotently applies versioned SQL migrations for an extension namespace.
func (s *Store) RegisterMigration(namespace string, sqls []string) error {
	if s == nil || s.closed.Load() {
		return ErrClosed
	}
	if s.readOnly {
		return ErrReadOnly
	}
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" || trimmed != namespace {
		return fmt.Errorf("%w: invalid migration namespace %q", ErrInvalidInput, namespace)
	}
	if trimmed == coreMigrationNamespace {
		return fmt.Errorf("%w: namespace %q is reserved", ErrMigrationConflict, coreMigrationNamespace)
	}
	return s.applyMigrations(context.Background(), trimmed, sqls)
}

func (s *Store) applyMigrations(ctx context.Context, namespace string, sqls []string) error {
	for i, stmt := range sqls {
		if strings.TrimSpace(stmt) == "" {
			return fmt.Errorf("%w: empty migration SQL at %s[%d]", ErrInvalidInput, namespace, i+1)
		}
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := execSQL(ctx, tx, schemaMigrationsTableSQL); err != nil {
			return err
		}
		applied, maxVer, err := loadAppliedMigrations(ctx, tx, namespace)
		if err != nil {
			return err
		}
		if len(sqls) < maxVer {
			return fmt.Errorf("%w: namespace %q has %d applied versions, got %d", ErrMigrationConflict, namespace, maxVer, len(sqls))
		}
		now := formatTime(nowUTC())
		for i, stmt := range sqls {
			ver := i + 1
			sum := sha256Hex(strings.TrimSpace(stmt))
			if prev, ok := applied[ver]; ok {
				if prev != sum {
					return fmt.Errorf("%w: namespace %q version %d checksum mismatch", ErrMigrationConflict, namespace, ver)
				}
				continue
			}
			if err := execSQL(ctx, tx, stmt); err != nil {
				return fmt.Errorf("apply migration %s v%d: %w", namespace, ver, err)
			}
			if err := execSQL(ctx, tx, `INSERT INTO schema_migrations (namespace, version, checksum, applied_at) VALUES (?, ?, ?, ?)`, namespace, ver, sum, now); err != nil {
				return fmt.Errorf("record migration %s v%d: %w", namespace, ver, err)
			}
		}
		return nil
	})
}

func loadAppliedMigrations(ctx context.Context, tx *sql.Tx, namespace string) (map[int]string, int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations WHERE namespace = ? ORDER BY version ASC`, namespace)
	if err != nil {
		return nil, 0, fmt.Errorf("query migrations for %q: %w", namespace, err)
	}
	defer func() { _ = rows.Close() }()
	applied, maxVer := make(map[int]string), 0
	for rows.Next() {
		var ver int
		var sum string
		if err := rows.Scan(&ver, &sum); err != nil {
			return nil, 0, err
		}
		applied[ver] = sum
		maxVer = max(maxVer, ver)
	}
	return applied, maxVer, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }
type dbRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func withTxVal[T any](ctx context.Context, s *Store, fn func(context.Context, *sql.Tx) (T, error)) (T, error) {
	var out T
	c := ctxOrBG(ctx)
	err := s.WithTx(c, func(tx *sql.Tx) error {
		var err error
		out, err = fn(c, tx)
		return err
	})
	return out, err
}

func readOne[T any](ctx context.Context, s *Store, query string, scan func(rowScanner) (T, error), args ...any) (T, error) {
	if s == nil || s.closed.Load() {
		var zero T
		return zero, ErrClosed
	}
	return queryOne(ctxOrBG(ctx), s.db, query, scan, args...)
}

func readList[T any](ctx context.Context, s *Store, query string, scan func(rowScanner) (T, error), args ...any) ([]T, error) {
	if s == nil || s.closed.Load() {
		return nil, ErrClosed
	}
	return listRows(ctxOrBG(ctx), s.db, query, scan, args...)
}

func resolvePageLimit(limit int) (int, error) {
	if limit == 0 {
		return DefaultPageLimit, nil
	}
	if limit < 0 || limit > MaxPageLimit {
		return 0, fmt.Errorf("%w: page limit must be between 1 and %d", ErrInvalidInput, MaxPageLimit)
	}
	return limit, nil
}

func buildPageResult[T any](rows []T, limit int, keyFn func(T) string) PageResult[T] {
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	if rows == nil {
		rows = []T{}
	}
	nextMarker := ""
	if hasMore {
		nextMarker = keyFn(rows[len(rows)-1])
	}
	return PageResult[T]{
		Items:      rows,
		NextMarker: nextMarker,
		HasMore:    hasMore,
	}
}

func queryOne[T any](ctx context.Context, db dbRunner, query string, scan func(rowScanner) (T, error), args ...any) (T, error) {
	v, err := scan(db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

func listRows[T any](ctx context.Context, db dbRunner, query string, scan func(rowScanner) (T, error), args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func execSQL(ctx context.Context, db dbRunner, query string, args ...any) error {
	_, err := db.ExecContext(ctx, query, args...)
	return mapSQLiteErr(err)
}

func execAffected(ctx context.Context, db dbRunner, query string, args ...any) error {
	res, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return mapSQLiteErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func nowUTC() time.Time             { return time.Now().UTC() }
func formatTime(t time.Time) string { return t.UTC().Format(fixedRFC3339NanoUTC) }
func ctxOrBG(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
func nullTime(t *time.Time) sql.NullString {
	if t == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(*t), Valid: true}
}
func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func parseTime(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q: %w", raw, err)
	}
	return t.UTC(), nil
}

func parseTimePtr(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func parseCreatedUpdated(cRaw, uRaw string, cDst, uDst *time.Time) error {
	var err error
	if *cDst, err = parseTime(cRaw); err != nil {
		return err
	}
	*uDst, err = parseTime(uRaw)
	return err
}

func normalizeJSON(raw json.RawMessage, fallback string, requireObject bool) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fallback, nil
	}
	if !json.Valid(trimmed) {
		return "", fmt.Errorf("%w: invalid JSON payload", ErrInvalidInput)
	}
	if requireObject && trimmed[0] != '{' {
		return "", fmt.Errorf("%w: expected JSON object, got %q", ErrInvalidInput, trimmed[0])
	}
	return string(trimmed), nil
}

func marshalJSONField(field string, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("%w: marshal %s: %w", ErrInvalidInput, field, err)
	}
	return string(raw), nil
}
