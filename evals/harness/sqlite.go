package harness

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	// Pure-Go SQLite driver used strictly in read-only mode to inspect persisted state.db.
	_ "modernc.org/sqlite"
)

// OpenStateDBReadOnly opens <homeDir>/state.db in SQLite read-only mode and registers Close on t.
func OpenStateDBReadOnly(t testing.TB, homeDir string) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(homeDir, "state.db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("state.db missing at %s: %v", dbPath, err)
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open read-only sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// VerifyNoSecretLeak verifies auth.json is 0600, optionally verifies state.db exists with tables
// and zero leaked secrets across all rows, and scans logs and every non-auth.json home file.
func VerifyNoSecretLeak(secrets []string, homeDir, logs string, requireStateDB bool) error {
	var active []string
	for _, s := range secrets {
		if s != "" {
			active = append(active, s)
		}
	}
	checkBytes := func(label string, data []byte) error {
		for _, sec := range active {
			if bytes.Contains(data, []byte(sec)) {
				return fmt.Errorf("hard invariant violation: plaintext secret leaked in %s", label)
			}
		}
		return nil
	}
	if err := checkBytes("process logs", []byte(logs)); err != nil {
		return err
	}
	authPath := filepath.Join(homeDir, "auth.json")
	info, err := os.Stat(authPath)
	if err != nil {
		return fmt.Errorf("required auth.json missing or unreadable: %w", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return fmt.Errorf("auth.json permissions = %04o, want 0600", info.Mode().Perm())
	}

	dbPath := filepath.Join(homeDir, "state.db")
	if _, err := os.Stat(dbPath); err != nil {
		if requireStateDB || !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("required state.db missing or unreadable: %w", err)
		}
	} else {
		dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", filepath.ToSlash(dbPath))
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return fmt.Errorf("open read-only sqlite: %w", err)
		}
		defer func() { _ = db.Close() }()

		tables, err := listSQLiteTablesErr(db)
		if err != nil {
			return err
		}
		if len(tables) == 0 {
			return fmt.Errorf("state.db at %s contains zero user tables", dbPath)
		}
		for _, tbl := range tables {
			if err := scanTableForSecretsErr(db, tbl, active); err != nil {
				return err
			}
		}
	}

	return filepath.WalkDir(homeDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk home %s: %w", filepath.Base(path), walkErr)
		}
		if d.IsDir() || path == authPath {
			return nil
		}
		//nolint:gosec // Scanning isolated eval home files (excluding auth.json) for secret leaks.
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return fmt.Errorf("read home file %s: %w", filepath.Base(path), rErr)
		}
		rel, _ := filepath.Rel(homeDir, path)
		if rel == "" {
			rel = filepath.Base(path)
		}
		return checkBytes(rel, raw)
	})
}

func listSQLiteTablesErr(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, fmt.Errorf("query sqlite_master: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan table name: %w", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sqlite_master: %w", err)
	}
	return tables, nil
}

func scanTableForSecretsErr(db *sql.DB, tbl string, secrets []string) error {
	if len(secrets) == 0 {
		return nil
	}
	//nolint:gosec // Table name comes from sqlite_master on read-only eval database.
	rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(tbl, `"`, `""`) + `"`)
	if err != nil {
		return fmt.Errorf("scan table %s: %w", tbl, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("columns for %s: %w", tbl, err)
	}
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return fmt.Errorf("scan row in %s: %w", tbl, err)
		}
		for i, v := range vals {
			var s string
			switch x := v.(type) {
			case string:
				s = x
			case []byte:
				s = string(x)
			default:
				continue
			}
			for _, sec := range secrets {
				if strings.Contains(s, sec) {
					return fmt.Errorf("hard invariant violation: plaintext secret leaked in state.db table %s column %s", tbl, cols[i])
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate rows in %s: %w", tbl, err)
	}
	return nil
}

// AssertNoSecretLeak verifies required home files exist, auth.json is 0600, and secret never appears in logs, state.db, or blobs/.
func AssertNoSecretLeak(t testing.TB, secret, homeDir, logs string) {
	t.Helper()
	if strings.TrimSpace(secret) == "" {
		t.Fatalf("secret must not be empty")
	}
	if strings.Contains(logs, secret) {
		t.Errorf("plaintext secret leaked in process logs")
	}
	authPath := filepath.Join(homeDir, "auth.json")
	info, err := os.Stat(authPath)
	if err != nil {
		t.Errorf("required auth.json missing or unreadable at %s: %v", authPath, err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("auth.json permissions = %04o, want 0600", info.Mode().Perm())
	}

	dbPath := filepath.Join(homeDir, "state.db")
	if _, err := os.Stat(dbPath); err != nil {
		t.Errorf("required state.db missing or unreadable at %s: %v", dbPath, err)
	} else {
		db := OpenStateDBReadOnly(t, homeDir)
		tables := listSQLiteTables(t, db)
		if len(tables) == 0 {
			t.Errorf("state.db at %s contains zero user tables", dbPath)
		}
		for _, tbl := range tables {
			scanTableForSecret(t, db, tbl, secret)
		}
	}

	blobsDir := filepath.Join(homeDir, "blobs")
	if _, err := os.Stat(blobsDir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stat blobs dir %s: %v", blobsDir, err)
		}
		return
	}
	if walkErr := filepath.WalkDir(blobsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		//nolint:gosec // Path is walked strictly within test-owned blobs directory.
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(raw), secret) {
			t.Errorf("plaintext secret leaked in blob file %s", filepath.Base(path))
		}
		return nil
	}); walkErr != nil {
		t.Errorf("scan blobs dir %s: %v", blobsDir, walkErr)
	}
}

func listSQLiteTables(t testing.TB, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	return tables
}

func scanTableForSecret(t testing.TB, db *sql.DB, tbl, secret string) {
	t.Helper()
	//nolint:gosec // Table name comes from sqlite_master on read-only test database.
	rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(tbl, `"`, `""`) + `"`)
	if err != nil {
		t.Fatalf("scan table %s: %v", tbl, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns for %s: %v", tbl, err)
	}
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan row in %s: %v", tbl, err)
		}
		for i, v := range vals {
			var s string
			switch x := v.(type) {
			case string:
				s = x
			case []byte:
				s = string(x)
			default:
				continue
			}
			if strings.Contains(s, secret) {
				t.Errorf("plaintext secret leaked in state.db table %s column %s", tbl, cols[i])
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate rows in %s: %v", tbl, err)
	}
}
