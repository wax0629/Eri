package harness

import (
	"database/sql"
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
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", filepath.ToSlash(filepath.Join(homeDir, "state.db")))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open read-only sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// AssertNoSecretLeak verifies secret does not appear in logs, state.db tables, or blobs/, and checks auth.json 0600 mode.
func AssertNoSecretLeak(t testing.TB, secret, homeDir, logs string) {
	t.Helper()
	if strings.TrimSpace(secret) == "" {
		t.Fatalf("secret must not be empty")
	}
	if strings.Contains(logs, secret) {
		t.Errorf("plaintext secret leaked in process logs")
	}
	if info, err := os.Stat(filepath.Join(homeDir, "auth.json")); err == nil && runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("auth.json permissions = %04o, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(homeDir, "state.db")); err == nil {
		db := OpenStateDBReadOnly(t, homeDir)
		for _, tbl := range listSQLiteTables(t, db) {
			scanTableForSecret(t, db, tbl, secret)
		}
	}
	_ = filepath.WalkDir(filepath.Join(homeDir, "blobs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		//nolint:gosec // Path is walked strictly within test-owned blobs directory.
		if raw, readErr := os.ReadFile(path); readErr == nil && strings.Contains(string(raw), secret) {
			t.Errorf("plaintext secret leaked in blob file %s", filepath.Base(path))
		}
		return nil
	})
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
