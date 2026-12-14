// Command checkdeps enforces Eri's 5-layer package dependency whitelist and zero-CGO import rules.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

const modulePath = "github.com/wax0629/eri"

type goListPkg struct {
	ImportPath   string   `json:"ImportPath"`
	Imports      []string `json:"Imports"`
	TestImports  []string `json:"TestImports"`
	XTestImports []string `json:"XTestImports"`
}

var forbiddenExternalImports = map[string]string{
	"C":                           "CGO pseudo-package is forbidden (zero-CGO invariant)",
	"github.com/mattn/go-sqlite3": "CGO SQLite driver is forbidden; use pure-Go modernc.org/sqlite",
}

func main() {
	if err := run(os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "checkdeps failed:\n%v\n", err)
		os.Exit(1)
	}
}

func run(w io.Writer) error {
	cmd := exec.Command("go", "list", "-json", "-tags=e2e", "./...")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go list -json ./... failed: %w\n%s", err, stderr.String())
	}

	pkgs, err := decodePackages(&stdout)
	if err != nil {
		return err
	}

	violations := validatePackages(modulePath, pkgs)
	if len(violations) > 0 {
		return errors.New(strings.Join(violations, "\n"))
	}

	_, _ = fmt.Fprintf(w, "checkdeps: OK (%d packages verified against 5-layer whitelist)\n", len(pkgs))
	return nil
}

func decodePackages(r io.Reader) ([]goListPkg, error) {
	dec := json.NewDecoder(r)
	var pkgs []goListPkg
	for {
		var p goListPkg
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func validatePackages(mod string, pkgs []goListPkg) []string {
	var violations []string
	for _, p := range pkgs {
		relPkg, ok := trimModule(mod, p.ImportPath)
		if !ok {
			continue
		}
		if !isAllowedTopLevel(relPkg) {
			violations = append(violations, fmt.Sprintf("  - %s: public Go packages are only allowed under pkg/ (plus cmd/, internal/, scripts/)", relPkg))
			continue
		}
		if !isAllowedPackage(relPkg) {
			violations = append(violations, fmt.Sprintf("  - %s: package path is not whitelisted by the 5-layer topology", relPkg))
			continue
		}

		for _, imp := range p.Imports {
			if msg := checkImport(mod, relPkg, imp, false); msg != "" {
				violations = append(violations, "  - "+msg)
			}
		}
		for _, imp := range append(append([]string(nil), p.TestImports...), p.XTestImports...) {
			if msg := checkImport(mod, relPkg, imp, true); msg != "" {
				violations = append(violations, "  - "+msg)
			}
		}
	}
	return violations
}

func checkImport(mod, relPkg, imp string, isTest bool) string {
	if reason, bad := forbiddenExternalImports[imp]; bad {
		return fmt.Sprintf("%s imports %q: %s", relPkg, imp, reason)
	}

	relImp, internal := trimModule(mod, imp)
	if !internal {
		return ""
	}

	// Self-import (e.g. XTestImports importing its own package under test) is always valid.
	if relImp == relPkg {
		return ""
	}

	// Production code must never import internal/testkit.
	if !isTest && hasPrefixDir(relImp, "internal/testkit") && !hasPrefixDir(relPkg, "internal/testkit") && !hasPrefixDir(relPkg, "internal/e2e") {
		return fmt.Sprintf("%s imports %s: production code must not import internal/testkit", relPkg, relImp)
	}
	// Tests across the repo may import internal/testkit.
	if isTest && hasPrefixDir(relImp, "internal/testkit") {
		return ""
	}

	if !isAllowedEdge(relPkg, relImp) {
		kind := "import"
		if isTest {
			kind = "test import"
		}
		return fmt.Sprintf("%s -> %s (%s): disallowed by 5-layer dependency whitelist", relPkg, relImp, kind)
	}
	return ""
}

func isAllowedTopLevel(rel string) bool {
	return hasPrefixDir(rel, "cmd") ||
		hasPrefixDir(rel, "pkg") ||
		hasPrefixDir(rel, "internal") ||
		hasPrefixDir(rel, "scripts")
}

func isAllowedPackage(rel string) bool {
	return hasPrefixDir(rel, "pkg/core/model") ||
		hasPrefixDir(rel, "pkg/core/store") ||
		rel == "pkg/core" ||
		hasPrefixDir(rel, "pkg/tools") ||
		moduleRoot(rel) != "" ||
		hasPrefixDir(rel, "internal/webui") ||
		hasPrefixDir(rel, "internal/builtin") ||
		hasPrefixDir(rel, "internal/server") ||
		hasPrefixDir(rel, "internal/cli") ||
		hasPrefixDir(rel, "internal/testkit") ||
		hasPrefixDir(rel, "internal/e2e") ||
		hasPrefixDir(rel, "cmd/eri") ||
		hasPrefixDir(rel, "scripts")
}

func isAllowedEdge(src, dst string) bool {
	switch {
	case hasPrefixDir(src, "pkg/core/model"):
		// Layer 1 leaf: only own subpackages.
		return hasPrefixDir(dst, "pkg/core/model")

	case hasPrefixDir(src, "pkg/core/store"):
		// Layer 2: only model and own subpackages.
		return hasPrefixDir(dst, "pkg/core/model") || hasPrefixDir(dst, "pkg/core/store")

	case src == "pkg/core":
		// Layer 3: only pkg/core/model and pkg/core/store (never pkg/tools, pkg/modules/*, or internal/*).
		return hasPrefixDir(dst, "pkg/core/model") || hasPrefixDir(dst, "pkg/core/store")

	case hasPrefixDir(src, "pkg/tools"):
		// Layer 4 standard tools: only pkg/core/... and own pkg/tools/... subtree (never pkg/modules/* or internal/*).
		return hasPrefixDir(dst, "pkg/core") || hasPrefixDir(dst, "pkg/tools")

	case moduleRoot(src) != "":
		// Layer 4 native modules: only pkg/core/... and own module subtree (zero cross-module, pkg/tools, or internal/* imports).
		if hasPrefixDir(dst, "pkg/core") {
			return true
		}
		return hasPrefixDir(dst, moduleRoot(src))

	case hasPrefixDir(src, "internal/webui"):
		return hasPrefixDir(dst, "internal/webui")

	case hasPrefixDir(src, "internal/builtin"):
		return hasPrefixDir(dst, "internal/builtin")

	case hasPrefixDir(src, "internal/server"):
		return hasPrefixDir(dst, "pkg/core") ||
			hasPrefixDir(dst, "pkg/tools") ||
			moduleRoot(dst) != "" ||
			hasPrefixDir(dst, "internal/webui") ||
			hasPrefixDir(dst, "internal/builtin") ||
			hasPrefixDir(dst, "internal/server")

	case hasPrefixDir(src, "internal/cli"):
		return hasPrefixDir(dst, "pkg/core") ||
			hasPrefixDir(dst, "pkg/tools") ||
			moduleRoot(dst) != "" ||
			hasPrefixDir(dst, "internal/server") ||
			hasPrefixDir(dst, "internal/cli")

	case hasPrefixDir(src, "internal/testkit"), hasPrefixDir(src, "internal/e2e"):
		return hasPrefixDir(dst, "pkg") || hasPrefixDir(dst, "internal")

	case hasPrefixDir(src, "cmd/eri"):
		return hasPrefixDir(dst, "internal/cli") || hasPrefixDir(dst, "cmd/eri")

	case hasPrefixDir(src, "scripts"):
		return hasPrefixDir(dst, src)

	default:
		return false
	}
}

func moduleRoot(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || parts[0] != "pkg" || parts[1] != "modules" || parts[2] == "" {
		return ""
	}
	return strings.Join(parts[:3], "/")
}

func trimModule(mod, importPath string) (string, bool) {
	if importPath == mod {
		return "", true
	}
	prefix := mod + "/"
	if strings.HasPrefix(importPath, prefix) {
		return strings.TrimPrefix(importPath, prefix), true
	}
	return "", false
}

func hasPrefixDir(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+"/")
}
