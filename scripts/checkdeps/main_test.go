package main

import (
	"strings"
	"testing"
)

func TestValidatePackagesAllowedEdges(t *testing.T) {
	t.Parallel()

	pkgs := []goListPkg{
		{ImportPath: modulePath + "/pkg/core/model", Imports: []string{"context", "net/http"}},
		{ImportPath: modulePath + "/pkg/core/store", Imports: []string{modulePath + "/pkg/core/model"}},
		{
			ImportPath:   modulePath + "/pkg/core",
			Imports:      []string{modulePath + "/pkg/core/model", modulePath + "/pkg/core/store"},
			XTestImports: []string{modulePath + "/pkg/core", modulePath + "/internal/testkit"},
		},
		{ImportPath: modulePath + "/pkg/tools", Imports: []string{modulePath + "/pkg/core", modulePath + "/pkg/core/model"}},
		{ImportPath: modulePath + "/pkg/tools/internal", Imports: []string{modulePath + "/pkg/tools", modulePath + "/pkg/core"}},
		{ImportPath: modulePath + "/pkg/modules/workspace", Imports: []string{modulePath + "/pkg/core", modulePath + "/pkg/core/store"}},
		{ImportPath: modulePath + "/pkg/modules/workspace/sub", Imports: []string{modulePath + "/pkg/modules/workspace", modulePath + "/pkg/core"}},
		{ImportPath: modulePath + "/pkg/modules/web", Imports: []string{modulePath + "/pkg/core"}},
		{ImportPath: modulePath + "/internal/webui", Imports: []string{"io/fs"}},
		{ImportPath: modulePath + "/internal/builtin", Imports: []string{"embed", "io/fs"}},
		{
			ImportPath: modulePath + "/internal/server",
			Imports: []string{
				modulePath + "/pkg/core",
				modulePath + "/pkg/tools",
				modulePath + "/pkg/modules/workspace",
				modulePath + "/internal/webui",
				modulePath + "/internal/builtin",
			},
		},
		{
			ImportPath: modulePath + "/internal/cli",
			Imports: []string{
				modulePath + "/pkg/core",
				modulePath + "/pkg/tools",
				modulePath + "/pkg/modules/workspace",
				modulePath + "/internal/server",
			},
		},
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
			name: "core imports tools",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core",
				Imports:    []string{modulePath + "/pkg/tools"},
			},
			wantSub: "pkg/core -> pkg/tools",
		},
		{
			name: "core imports module",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core",
				Imports:    []string{modulePath + "/pkg/modules/workspace"},
			},
			wantSub: "pkg/core -> pkg/modules/workspace",
		},
		{
			name: "core imports internal",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core",
				Imports:    []string{modulePath + "/internal/server"},
			},
			wantSub: "pkg/core -> internal/server",
		},
		{
			name: "tools imports module",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/tools",
				Imports:    []string{modulePath + "/pkg/modules/workspace"},
			},
			wantSub: "pkg/tools -> pkg/modules/workspace",
		},
		{
			name: "tools test imports module",
			pkg: goListPkg{
				ImportPath:  modulePath + "/pkg/tools",
				TestImports: []string{modulePath + "/pkg/modules/web"},
			},
			wantSub: "pkg/tools -> pkg/modules/web (test import)",
		},
		{
			name: "tools imports internal",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/tools",
				Imports:    []string{modulePath + "/internal/server"},
			},
			wantSub: "pkg/tools -> internal/server",
		},
		{
			name: "module imports tools",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/modules/workspace",
				Imports:    []string{modulePath + "/pkg/tools"},
			},
			wantSub: "pkg/modules/workspace -> pkg/tools",
		},
		{
			name: "cross-module import",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/modules/telemetry",
				Imports:    []string{modulePath + "/pkg/modules/context"},
			},
			wantSub: "pkg/modules/telemetry -> pkg/modules/context",
		},
		{
			name: "module imports internal",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/modules/workspace",
				Imports:    []string{modulePath + "/internal/server"},
			},
			wantSub: "pkg/modules/workspace -> internal/server",
		},
		{
			name: "legacy pkg/ext package without internal imports is rejected",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/ext/coding",
				Imports:    []string{"os"},
			},
			wantSub: "pkg/ext/coding: package path is not whitelisted",
		},
		{
			name: "removed pkg/core/tool package with zero imports is rejected",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core/tool",
			},
			wantSub: "pkg/core/tool: package path is not whitelisted",
		},
		{
			name: "bare pkg/modules root package is rejected",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/modules",
				Imports:    []string{modulePath + "/pkg/core"},
			},
			wantSub: "pkg/modules: package path is not whitelisted",
		},
		{
			name: "unwhitelisted internal package with zero imports is rejected",
			pkg: goListPkg{
				ImportPath: modulePath + "/internal/stray",
			},
			wantSub: "internal/stray: package path is not whitelisted",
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
			name: "store imports core",
			pkg: goListPkg{
				ImportPath: modulePath + "/pkg/core/store",
				Imports:    []string{modulePath + "/pkg/core"},
			},
			wantSub: "pkg/core/store -> pkg/core",
		},
		{
			name: "server imports cli",
			pkg: goListPkg{
				ImportPath: modulePath + "/internal/server",
				Imports:    []string{modulePath + "/internal/cli"},
			},
			wantSub: "internal/server -> internal/cli",
		},
		{
			name: "webui imports core",
			pkg: goListPkg{
				ImportPath: modulePath + "/internal/webui",
				Imports:    []string{modulePath + "/pkg/core"},
			},
			wantSub: "internal/webui -> pkg/core",
		},
		{
			name: "builtin imports core",
			pkg: goListPkg{
				ImportPath: modulePath + "/internal/builtin",
				Imports:    []string{modulePath + "/pkg/core"},
			},
			wantSub: "internal/builtin -> pkg/core",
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

func TestIsAllowedEdgeRejectsBareModulesRoot(t *testing.T) {
	t.Parallel()

	if isAllowedEdge("pkg/modules", "pkg/core") {
		t.Fatal("isAllowedEdge(pkg/modules -> pkg/core) = true, want false")
	}
	if isAllowedEdge("internal/server", "pkg/modules") {
		t.Fatal("isAllowedEdge(internal/server -> pkg/modules) = true, want false")
	}
}
