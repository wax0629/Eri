// Command checkdeps enforces Eri's 5-layer dependency whitelist, evals/ black-box boundary, and zero-CGO rules.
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

var checkTagSets = []string{"", "e2e", "eval", "eval_agent", "race", "eval,race", "eval_agent,race"}

type goListPkg struct {
	ImportPath   string   `json:"ImportPath"`
	Name         string   `json:"Name"`
	ForTest      string   `json:"ForTest"`
	Standard     bool     `json:"Standard"`
	CgoFiles     []string `json:"CgoFiles"`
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
	return runInDir(".", modulePath, w)
}

func runInDir(dir, mod string, w io.Writer) error {
	seenPkgs := make(map[string]struct{})
	seenViolations := make(map[string]struct{})
	var violations []string

	addViolation := func(v string) {
		if _, dup := seenViolations[v]; dup {
			return
		}
		seenViolations[v] = struct{}{}
		violations = append(violations, v)
	}

	for _, tags := range checkTagSets {
		pkgs, err := listPackages(dir, tags)
		if err != nil {
			return err
		}
		var evalPkgs []string
		for _, p := range pkgs {
			seenPkgs[p.ImportPath] = struct{}{}
			if rel, ok := trimModule(mod, p.ImportPath); ok && hasPrefixDir(rel, "evals") {
				evalPkgs = append(evalPkgs, p.ImportPath)
			}
		}
		for _, v := range validatePackages(mod, pkgs) {
			addViolation(v)
		}
		if len(evalPkgs) == 0 {
			continue
		}
		depPkgs, err := listEvalDeps(dir, tags, evalPkgs)
		if err != nil {
			addViolation("  - " + err.Error())
			continue
		}
		for _, v := range validateEvalClosure(mod, depPkgs) {
			addViolation(v)
		}
	}

	if len(violations) > 0 {
		return errors.New(strings.Join(violations, "\n"))
	}

	_, _ = fmt.Fprintf(w, "checkdeps: OK (%d packages verified across %d tag sets)\n", len(seenPkgs), len(checkTagSets))
	return nil
}

func listPackages(dir, tags string) ([]goListPkg, error) {
	args := []string{"list", "-json"}
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	args = append(args, "./...")
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go %s failed: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return decodePackages(&stdout)
}

// listEvalDeps resolves the full transitive test/runtime dependency closure of evals/...;
// non-race passes enforce CGO_ENABLED=0 buildability while race passes run under CGO_ENABLED=1
// so dual-mode (!cgo stub + cgo) packages expose CgoFiles and cgo-only testdata imports.
func listEvalDeps(dir, tags string, evalPkgs []string) ([]goListPkg, error) {
	args := []string{"list", "-deps", "-test", "-json"}
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	args = append(args, evalPkgs...)
	cgoEnabled := "0"
	for _, tag := range strings.Split(tags, ",") {
		if tag == "race" {
			cgoEnabled = "1"
			break
		}
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED="+cgoEnabled)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("evals zero-CGO dependency check (CGO_ENABLED=%s go %s) failed: %w\n%s", cgoEnabled, strings.Join(args, " "), err, stderr.String())
	}
	return decodePackages(&stdout)
}

func validateEvalClosure(mod string, pkgs []goListPkg) []string {
	var violations []string
	for _, p := range pkgs {
		if p.Standard {
			continue
		}
		ownerPath := p.ImportPath
		if p.ForTest != "" {
			ownerPath = p.ForTest
		} else if p.Name == "main" && strings.HasSuffix(ownerPath, ".test") {
			ownerPath = strings.TrimSuffix(ownerPath, ".test")
		}

		if reason, bad := forbiddenExternalImports[ownerPath]; bad {
			violations = append(violations, fmt.Sprintf("  - evals transitive dependency %q: %s", ownerPath, reason))
		}
		if len(p.CgoFiles) > 0 {
			violations = append(violations, fmt.Sprintf("  - evals transitive dependency %s uses CGO (%s): zero-CGO invariant", ownerPath, strings.Join(p.CgoFiles, ", ")))
		}
		if rel, ok := trimModule(mod, ownerPath); ok && !hasPrefixDir(rel, "evals") {
			violations = append(violations, fmt.Sprintf("  - evals transitive dependency -> %s: evals/ must remain black-box (only evals/..., stdlib, or pure-Go external modules allowed)", rel))
		}
	}
	return violations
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
			violations = append(violations, fmt.Sprintf("  - %s: public Go packages are only allowed under pkg/ (plus cmd/, internal/, scripts/, evals/)", relPkg))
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

	if relImp == relPkg {
		return ""
	}

	// Checked before the testkit allowance so tests under evals/ stay strictly black-box.
	if hasPrefixDir(relPkg, "evals") {
		if hasPrefixDir(relImp, "evals") {
			return ""
		}
		kind := "import"
		if isTest {
			kind = "test import"
		}
		return fmt.Sprintf("%s -> %s (%s): evals/ must remain black-box (only evals/..., stdlib, or pure-Go external modules allowed)", relPkg, relImp, kind)
	}

	if !isTest && hasPrefixDir(relImp, "internal/testkit") && !hasPrefixDir(relPkg, "internal/testkit") && !hasPrefixDir(relPkg, "internal/e2e") {
		return fmt.Sprintf("%s imports %s: production code must not import internal/testkit", relPkg, relImp)
	}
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
		hasPrefixDir(rel, "scripts") ||
		hasPrefixDir(rel, "evals")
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
		hasPrefixDir(rel, "scripts") ||
		hasPrefixDir(rel, "evals")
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

	case hasPrefixDir(src, "evals"):
		return hasPrefixDir(dst, "evals")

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
