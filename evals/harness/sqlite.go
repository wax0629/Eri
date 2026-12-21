package harness

import (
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
