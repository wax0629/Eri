package main

import (
	"strings"
	"testing"
)

func TestValidatePackagesAllowedEdges(t *testing.T) {
	t.Parallel()

	pkgs := []goListPkg{
		{ImportPath: modulePath + "/pkg/core/model", Imports: []string{"context", "net/http"}},
		{ImportPath: modulePath + "/pkg/core/tool", Imports: []string{modulePath + "/pkg/core/model"}},
		{ImportPath: modulePath + "/pkg/core/store", Imports: []string{modulePath + "/pkg/core/model"}},
		{
			ImportPath:   modulePath + "/pkg/core",
			Imports:      []string{modulePath + "/pkg/core/model", modulePath + "/pkg/core/tool", modulePath + "/pkg/core/store"},
			XTestImports: []string{modulePath + "/pkg/core", modulePath + "/internal/testkit"},
		},
		{ImportPath: modulePath + "/pkg/ext/coding", Imports: []string{modulePath + "/pkg/core", modulePath + "/pkg/core/store"}},
		{ImportPath: modulePath + "/internal/webui", Imports: []string{"io/fs"}},
		{ImportPath: modulePath + "/internal/builtin", Imports: []string{"embed", "io/fs"}},
		{
			ImportPath: modulePath + "/internal/server",
			Imports: []string{
				modulePath + "/pkg/core",
				modulePath + "/pkg/ext/coding",
				modulePath + "/internal/webui",
				modulePath + "/internal/builtin",
			},
		},
		{ImportPath: modulePath + "/internal/cli", Imports: []string{modulePath + "/pkg/core", modulePath + "/internal/server"}},
		{ImportPath: modulePath + "/cmd/eri", Imports: []string{modulePath + "/internal/cli"}},
	}

	if got := validatePackages(modulePath, pkgs); len(got) != 0 {
		t.Fatalf("expected zero violations, got:\n%s", strings.Join(got, "\n"))
	}
}

func TestValidatePackagesRejectsViolations(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pkg     goListPkg
		wantSub string
	}{
		{
			name: "core imports ext",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core",
				Imports:    []string{modulePath + "/pkg/ext/coding"},
			},
			wantSub: "pkg/core -> pkg/ext/coding",
		},
		{
			name: "cross-ext import",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/ext/telemetry",
				Imports:    []string{modulePath + "/pkg/ext/context"},
			},
			wantSub: "pkg/ext/telemetry -> pkg/ext/context",
		},
		{
			name: "ext imports internal",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/ext/coding",
				Imports:    []string{modulePath + "/internal/server"},
			},
			wantSub: "pkg/ext/coding -> internal/server",
		},
		{
			name: "model leaf imports store",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core/model",
				Imports:    []string{modulePath + "/pkg/core/store"},
			},
			wantSub: "pkg/core/model -> pkg/core/store",
		},
		{
			name: "tool imports sibling store",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core/tool",
				Imports:    []string{modulePath + "/pkg/core/store"},
			},
			wantSub: "pkg/core/tool -> pkg/core/store",
		},
		{
			name: "stray public package outside pkg",
			pkg: goListPkg{
				ImportPath: modulePath + "/foo/bar",
			},
			wantSub: "public Go packages are only allowed under pkg/",
		},
		{
			name: "production code imports testkit",
			pkg: goListPkg{
				ImportPath: modulePath + "/internal/server",
				Imports:    []string{modulePath + "/internal/testkit"},
			},
			wantSub: "production code must not import internal/testkit",
		},
		{
			name: "forbidden CGO pseudo-package",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core/store",
				Imports:    []string{"C"},
			},
			wantSub: "zero-CGO invariant",
		},
		{
			name: "forbidden mattn sqlite3",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core/store",
				Imports:    []string{"github.com/mattn/go-sqlite3"},
			},
			wantSub: "modernc.org/sqlite",
		},
		{
			name: "cmd imports server directly bypassing cli",
			pkg: goListPkg{
				ImportPath: modulePath + "/cmd/eri",
				Imports:    []string{modulePath + "/internal/server"},
			},
			wantSub: "cmd/eri -> internal/server",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := validatePackages(modulePath, []goListPkg{tc.pkg})
			if len(got) == 0 {
				t.Fatalf("expected violation containing %q, got none", tc.wantSub)
			}
			joined := strings.Join(got, "\n")
			if !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("violations = %q, want substring %q", joined, tc.wantSub)
			}
		})
	}
}
