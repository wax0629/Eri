package main

import (
	"bytes"
	"os"
	"path/filepath"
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
		{ImportPath: modulePath + "/evals/harness", Imports: []string{"context", "database/sql", "modernc.org/sqlite"}},
		{
			ImportPath:   modulePath + "/evals/acceptance",
			TestImports:  []string{"testing", modulePath + "/evals/harness"},
			XTestImports: []string{"testing", modulePath + "/evals/harness"},
		},
		{ImportPath: modulePath + "/evals/agent", Imports: []string{"context", modulePath + "/evals/harness"}},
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
		{
			name: "evals harness imports pkg/core/store",
			pkg: goListPkg{
				ImportPath: modulePath + "/evals/harness",
				Imports:    []string{modulePath + "/pkg/core/store"},
			},
			wantSub: "evals/harness -> pkg/core/store (import)",
		},
		{
			name: "evals acceptance test imports pkg/core",
			pkg: goListPkg{
				ImportPath:  modulePath + "/evals/acceptance",
				TestImports: []string{modulePath + "/pkg/core"},
			},
			wantSub: "evals/acceptance -> pkg/core (test import)",
		},
		{
			name: "evals acceptance test imports internal/testkit",
			pkg: goListPkg{
				ImportPath:  modulePath + "/evals/acceptance",
				TestImports: []string{modulePath + "/internal/testkit"},
			},
			wantSub: "evals/acceptance -> internal/testkit (test import)",
		},
		{
			name: "evals acceptance xtest imports internal/testkit",
			pkg: goListPkg{
				ImportPath:   modulePath + "/evals/acceptance",
				XTestImports: []string{modulePath + "/internal/testkit"},
			},
			wantSub: "evals/acceptance -> internal/testkit (test import)",
		},
		{
			name: "evals agent imports internal/server",
			pkg: goListPkg{
				ImportPath: modulePath + "/evals/agent",
				Imports:    []string{modulePath + "/internal/server"},
			},
			wantSub: "evals/agent -> internal/server (import)",
		},
		{
			name: "evals harness imports cmd/eri",
			pkg: goListPkg{
				ImportPath: modulePath + "/evals/harness",
				Imports:    []string{modulePath + "/cmd/eri"},
			},
			wantSub: "evals/harness -> cmd/eri (import)",
		},
		{
			name: "evals harness imports scripts/checkdeps",
			pkg: goListPkg{
				ImportPath: modulePath + "/evals/harness",
				Imports:    []string{modulePath + "/scripts/checkdeps"},
			},
			wantSub: "evals/harness -> scripts/checkdeps (import)",
		},
		{
			name: "evals harness imports forbidden CGO pseudo-package",
			pkg: goListPkg{
				ImportPath: modulePath + "/evals/harness",
				Imports:    []string{"C"},
			},
			wantSub: "zero-CGO invariant",
		},
		{
			name: "evals harness imports forbidden mattn sqlite3",
			pkg: goListPkg{
				ImportPath: modulePath + "/evals/harness",
				Imports:    []string{"github.com/mattn/go-sqlite3"},
			},
			wantSub: "modernc.org/sqlite",
		},
		{
			name: "server imports evals harness",
			pkg: goListPkg{
				ImportPath: modulePath + "/internal/server",
				Imports:    []string{modulePath + "/evals/harness"},
			},
			wantSub: "internal/server -> evals/harness",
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

func TestRunInDirEnforcesBuildTaggedEvals(t *testing.T) {
	t.Parallel()

	writeFiles := func(t *testing.T, root string, files map[string]string) {
		t.Helper()
		for rel, content := range files {
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}
	}

	baseFiles := map[string]string{
		"go.mod":                      "module " + modulePath + "\n\ngo 1.24.0\n",
		"pkg/core/core.go":            "package core\n\nconst Marker = 1\n",
		"internal/testkit/testkit.go": "package testkit\n\nconst Marker = 1\n",
		"evals/harness/harness.go":    "package harness\n\nconst Marker = 1\n",
	}

	t.Run("accepts clean eval and eval_agent build-tagged packages", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, baseFiles)
		writeFiles(t, dir, map[string]string{
			"evals/acceptance/a1_test.go": "//go:build eval\n\npackage acceptance_test\n\nimport (\n\t\"testing\"\n\t_ \"" + modulePath + "/evals/harness\"\n)\n\nfunc TestA1(t *testing.T) {}\n",
			"evals/agent/main.go":         "//go:build eval_agent\n\npackage main\n\nimport _ \"" + modulePath + "/evals/harness\"\n\nfunc main() {}\n",
		})

		var out bytes.Buffer
		if err := runInDir(dir, modulePath, &out); err != nil {
			t.Fatalf("runInDir() error = %v, want nil", err)
		}
		if !strings.Contains(out.String(), "checkdeps: OK") {
			t.Fatalf("output = %q, want checkdeps: OK", out.String())
		}
	})

	t.Run("rejects violations hidden behind eval and eval_agent build tags", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, baseFiles)
		writeFiles(t, dir, map[string]string{
			"evals/acceptance/a1_test.go": "//go:build eval\n\npackage acceptance_test\n\nimport (\n\t\"testing\"\n\t_ \"" + modulePath + "/pkg/core\"\n)\n\nfunc TestA1(t *testing.T) {}\n",
			"evals/agent/g1_test.go":      "//go:build eval_agent\n\npackage agent_test\n\nimport (\n\t\"testing\"\n\t_ \"" + modulePath + "/internal/testkit\"\n)\n\nfunc TestG1(t *testing.T) {}\n",
		})

		var out bytes.Buffer
		err := runInDir(dir, modulePath, &out)
		if err == nil {
			t.Fatal("runInDir() error = nil, want violations for eval and eval_agent tags")
		}
		for _, want := range []string{
			"evals/acceptance -> pkg/core (test import)",
			"evals/agent -> internal/testkit (test import)",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), want)
			}
		}
	})

	t.Run("rejects transitive import via testdata package", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, baseFiles)
		writeFiles(t, dir, map[string]string{
			"evals/harness/testdata/kit/kit.go": "package kit\n\nimport _ \"" + modulePath + "/internal/testkit\"\n",
			"evals/acceptance/a1_test.go":       "//go:build eval\n\npackage acceptance_test\n\nimport (\n\t\"testing\"\n\t_ \"" + modulePath + "/evals/harness/testdata/kit\"\n)\n\nfunc TestA1(t *testing.T) {}\n",
		})

		var out bytes.Buffer
		err := runInDir(dir, modulePath, &out)
		if err == nil {
			t.Fatal("runInDir() error = nil, want transitive testdata violation")
		}
		if !strings.Contains(err.Error(), "evals transitive dependency -> internal/testkit") {
			t.Fatalf("error = %q, want transitive internal/testkit violation", err.Error())
		}
	})

	t.Run("rejects race-only and default-only evals test imports", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, baseFiles)
		writeFiles(t, dir, map[string]string{
			"evals/harness/race_test.go":    "//go:build race\n\npackage harness_test\n\nimport (\n\t\"testing\"\n\t_ \"" + modulePath + "/internal/testkit\"\n)\n\nfunc TestRace(t *testing.T) {}\n",
			"evals/harness/default_test.go": "//go:build !e2e && !eval && !eval_agent\n\npackage harness_test\n\nimport (\n\t\"testing\"\n\t_ \"" + modulePath + "/pkg/core\"\n)\n\nfunc TestDefault(t *testing.T) {}\n",
		})

		var out bytes.Buffer
		err := runInDir(dir, modulePath, &out)
		if err == nil {
			t.Fatal("runInDir() error = nil, want race and default tag violations")
		}
		for _, want := range []string{
			"evals/harness -> internal/testkit (test import)",
			"evals/harness -> pkg/core (test import)",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), want)
			}
		}
	})

	t.Run("rejects third-party CGO dependency imported by evals", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, baseFiles)
		writeFiles(t, dir, map[string]string{
			"go.mod":                    "module " + modulePath + "\n\ngo 1.24.0\n\nrequire example.com/cgodrv v0.0.0\n\nreplace example.com/cgodrv => ./third_party/cgodrv\n",
			"third_party/cgodrv/go.mod": "module example.com/cgodrv\n\ngo 1.24.0\n",
			"third_party/cgodrv/drv.go": "package cgodrv\n\nimport \"C\"\n\nconst Marker = 1\n",
			"evals/harness/cgo.go":      "package harness\n\nimport _ \"example.com/cgodrv\"\n",
		})

		var out bytes.Buffer
		err := runInDir(dir, modulePath, &out)
		if err == nil {
			t.Fatal("runInDir() error = nil, want zero-CGO violation for third-party CGO driver")
		}
		if !strings.Contains(err.Error(), "zero-CGO") {
			t.Fatalf("error = %q, want zero-CGO error", err.Error())
		}
	})

	t.Run("rejects dual-mode CGO dependency with !cgo stub imported by evals", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, baseFiles)
		writeFiles(t, dir, map[string]string{
			"go.mod":                      "module " + modulePath + "\n\ngo 1.24.0\n\nrequire example.com/cgodual v0.0.0\n\nreplace example.com/cgodual => ./third_party/cgodual\n",
			"third_party/cgodual/go.mod":  "module example.com/cgodual\n\ngo 1.24.0\n",
			"third_party/cgodual/cgo.go":  "package cgodual\n\nimport \"C\"\n\nconst Marker = 1\n",
			"third_party/cgodual/stub.go": "//go:build !cgo\n\npackage cgodual\n\nconst Marker = 1\n",
			"evals/harness/dual.go":       "package harness\n\nimport _ \"example.com/cgodual\"\n",
		})

		var out bytes.Buffer
		err := runInDir(dir, modulePath, &out)
		if err == nil {
			t.Fatal("runInDir() error = nil, want CgoFiles violation for dual-mode CGO driver")
		}
		want := "evals transitive dependency example.com/cgodual uses CGO (cgo.go): zero-CGO invariant"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want substring %q", err.Error(), want)
		}
	})
}
