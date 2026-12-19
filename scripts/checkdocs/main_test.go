package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPassesOnCurrentRepo(t *testing.T) {
	root := filepath.Join("..", "..")
	var out bytes.Buffer
	if err := run(root, &out); err != nil {
		t.Fatalf("checkdocs failed on real repo:\n%v", err)
	}
	if !strings.Contains(out.String(), "checkdocs: OK") {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func TestCheckDocsDetectsDrift(t *testing.T) {
	t.Run("missing route in docs", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "internal/server/routes.go"), `package server
import "net/http"
func register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/items", nil)
	mux.HandleFunc("POST /api/items", nil)
}
`)
		var out bytes.Buffer
		err := run(root, &out)
		if err == nil || !strings.Contains(err.Error(), "missing in docs/api/*.md: POST /api/items") {
			t.Fatalf("expected missing route error, got: %v", err)
		}
	})

	t.Run("stale route in docs table", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "docs/api/items.md"), `# Items
| `+"`GET /api/items`"+` | list |
| `+"`DELETE /api/items/{id}`"+` | stale |
`)
		var out bytes.Buffer
		err := run(root, &out)
		if err == nil || !strings.Contains(err.Error(), "stale in docs/api/items.md:3: DELETE /api/items/{id}") {
			t.Fatalf("expected stale route error, got: %v", err)
		}
	})

	t.Run("prose negative example route is not flagged as stale", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "docs/api/items.md"), `# Items
| `+"`GET /api/items`"+` | list |

Other methods such as `+"`POST /api/items`"+` return 405.
`)
		var out bytes.Buffer
		if err := run(root, &out); err != nil {
			t.Fatalf("prose negative example should not trigger stale error: %v", err)
		}
	})

	t.Run("concrete http example matches parameterized route", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "internal/server/routes.go"), `package server
import "net/http"
func register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/items/{item_id}", nil)
}
`)
		writeFile(t, filepath.Join(root, "docs/api/items.md"), "# Items\n| `GET /api/items/{item_id}` | get |\n\n```http\nGET /api/items/item_123 HTTP/1.1\n```\n")
		var out bytes.Buffer
		if err := run(root, &out); err != nil {
			t.Fatalf("concrete example matching template should pass: %v", err)
		}
	})

	t.Run("wrong parameter name in docs template is flagged", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "internal/server/routes.go"), `package server
import "net/http"
func register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/items/{item_id}", nil)
}
`)
		writeFile(t, filepath.Join(root, "docs/api/items.md"), "# Items\n| `GET /api/items/{item_id}` | get |\n| `GET /api/items/{wrong_id}` | typo |\n")
		var out bytes.Buffer
		err := run(root, &out)
		if err == nil || !strings.Contains(err.Error(), "stale in docs/api/items.md:3: GET /api/items/{wrong_id}") {
			t.Fatalf("expected stale wrong parameter error, got: %v", err)
		}
	})

	t.Run("missing error code in docs", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "internal/server/envelope.go"), `package server
const (
	ErrCodeNotFound = "not_found"
	ErrCodeTooFast  = "too_fast"
)
`)
		var out bytes.Buffer
		err := run(root, &out)
		if err == nil || !strings.Contains(err.Error(), "error code missing in docs/api/README.md: too_fast") {
			t.Fatalf("expected missing error code error, got: %v", err)
		}
	})

	t.Run("stale error code in docs", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "docs/api/README.md"), `# API
| `+"`not_found`"+` | `+"`404`"+` | missing |
| `+"`legacy_gone`"+` | `+"`410`"+` | removed |
`)
		var out bytes.Buffer
		err := run(root, &out)
		if err == nil || !strings.Contains(err.Error(), "stale error code in docs/api/README.md:3: legacy_gone") {
			t.Fatalf("expected stale error code error, got: %v", err)
		}
	})

	t.Run("broken relative markdown link", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "README.md"), `# Repo
See [missing](docs/api/nonexistent.md#section).
`)
		var out bytes.Buffer
		err := run(root, &out)
		if err == nil || !strings.Contains(err.Error(), "broken link in README.md:2 -> docs/api/nonexistent.md") {
			t.Fatalf("expected broken link error, got: %v", err)
		}
	})

	t.Run("links inside fenced code blocks and inline code are ignored", func(t *testing.T) {
		root := writeFixtureRepo(t)
		writeFile(t, filepath.Join(root, "README.md"), "# Repo\nInline `[fake](nope.md)`.\n```md\n[also-fake](nope2.md)\n```\nSee [valid](docs/api/items.md#top).\n")
		var out bytes.Buffer
		if err := run(root, &out); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func writeFixtureRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "internal/server/routes.go"), `package server
import "net/http"
func register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/items", nil)
}
`)
	writeFile(t, filepath.Join(root, "internal/server/envelope.go"), `package server
const (
	ErrCodeNotFound = "not_found"
)
`)
	writeFile(t, filepath.Join(root, "docs/api/README.md"), `# API
| `+"`not_found`"+` | `+"`404`"+` | not found |
`)
	writeFile(t, filepath.Join(root, "docs/api/items.md"), `# Items
| `+"`GET /api/items`"+` | list items |
`)
	writeFile(t, filepath.Join(root, "README.md"), `# Fixture
See [API](docs/api/README.md).
`)
	return root
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
