// Command checkdocs enforces deterministic anti-drift invariants between server
// code and repository documentation:
//  1. Bidirectional alignment between /api/* routes registered in internal/server/*.go
//     and endpoint declarations in docs/api/*.md.
//  2. Bidirectional alignment between ErrCode* constants in internal/server/envelope.go
//     and the error-code table in docs/api/README.md.
//  3. Valid relative Markdown links across README.md, AGENTS.md, docs/, and .agents/.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	httpRoutePattern        = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE)\s+(/api(?:/[^\s?` + "`" + `]*)?)$`)
	docInlineRoutePattern   = regexp.MustCompile("`(GET|POST|PUT|PATCH|DELETE)\\s+(/api(?:/[^\\s?`]+)?)`")
	docTableRoutePattern    = regexp.MustCompile(`^\|\s*` + "`" + `(GET|POST|PUT|PATCH|DELETE)\s+(/api(?:/[^\s?` + "`" + `]*)?)` + "`" + `\s*\|`)
	docHTTPBlockLinePattern = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE)\s+(/api(?:/[^\s?]+)?)(?:\?[^\s]*)?(?:\s+HTTP/\S+)?$`)
	docErrorTablePattern    = regexp.MustCompile(`^\|\s*` + "`" + `([a-z][a-z0-9_]+)` + "`" + `\s*\|\s*` + "`" + `([1-5][0-9]{2})` + "`" + `\s*\|`)
	mdLinkPattern           = regexp.MustCompile(`!?\[[^\]]*\]\(([^)]+)\)`)
	inlineCodePattern       = regexp.MustCompile("`[^`]*`")
)

type report struct {
	codeRoutes int
	docRoutes  int
	errorCodes int
	mdFiles    int
	links      int
}

func main() {
	rootFlag := flag.String("root", ".", "repository root directory")
	flag.Parse()

	if err := run(*rootFlag, os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "checkdocs failed:\n%v\n", err)
		os.Exit(1)
	}
}

func run(root string, w io.Writer) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve root %q: %w", root, err)
	}

	var violations []string
	var rep report

	routeViolations, codeCount, docCount, err := checkAPIRoutes(absRoot)
	if err != nil {
		return err
	}
	rep.codeRoutes = codeCount
	rep.docRoutes = docCount
	violations = append(violations, routeViolations...)

	errCodeViolations, errCodeCount, err := checkErrorCodes(absRoot)
	if err != nil {
		return err
	}
	rep.errorCodes = errCodeCount
	violations = append(violations, errCodeViolations...)

	linkViolations, mdFiles, links, err := checkMarkdownLinks(absRoot)
	if err != nil {
		return err
	}
	rep.mdFiles = mdFiles
	rep.links = links
	violations = append(violations, linkViolations...)

	if len(violations) > 0 {
		return errors.New(strings.Join(violations, "\n"))
	}

	_, _ = fmt.Fprintf(
		w,
		"checkdocs: OK (%d API routes, %d error codes, %d links across %d markdown files verified)\n",
		rep.codeRoutes,
		rep.errorCodes,
		rep.links,
		rep.mdFiles,
	)
	return nil
}

func checkAPIRoutes(root string) ([]string, int, int, error) {
	codeRoutes, err := extractServerRoutes(filepath.Join(root, "internal", "server"))
	if err != nil {
		return nil, 0, 0, err
	}
	mentionedRoutes, declaredRoutes, err := extractDocRoutes(filepath.Join(root, "docs", "api"))
	if err != nil {
		return nil, 0, 0, err
	}

	var violations []string
	for _, route := range sortedKeys(codeRoutes) {
		if !mentionedRoutes[route] {
			violations = append(violations, fmt.Sprintf("  - missing in docs/api/*.md: %s (registered in %s)", route, codeRoutes[route]))
		}
	}
	for _, route := range sortedKeys(declaredRoutes) {
		if !matchesRegisteredRoute(route, codeRoutes) {
			violations = append(violations, fmt.Sprintf("  - stale in %s: %s (not registered in internal/server/*.go)", declaredRoutes[route], route))
		}
	}
	return violations, len(codeRoutes), len(declaredRoutes), nil
}

func matchesRegisteredRoute(docRoute string, codeRoutes map[string]string) bool {
	if _, ok := codeRoutes[docRoute]; ok {
		return true
	}
	// Parameterized declarations (containing '{') must match registered templates verbatim.
	if strings.Contains(docRoute, "{") {
		return false
	}
	docMethod, docPath, ok := strings.Cut(docRoute, " ")
	if !ok {
		return false
	}
	docSegs := strings.Split(strings.TrimPrefix(docPath, "/"), "/")
	for codeRoute := range codeRoutes {
		codeMethod, codePath, ok := strings.Cut(codeRoute, " ")
		if !ok || codeMethod != docMethod {
			continue
		}
		codeSegs := strings.Split(strings.TrimPrefix(codePath, "/"), "/")
		if len(codeSegs) != len(docSegs) {
			continue
		}
		matched := true
		for i := range codeSegs {
			cs := codeSegs[i]
			if strings.HasPrefix(cs, "{") && strings.HasSuffix(cs, "}") {
				if docSegs[i] == "" {
					matched = false
					break
				}
				continue
			}
			if cs != docSegs[i] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func extractServerRoutes(serverDir string) (map[string]string, error) {
	entries, err := os.ReadDir(serverDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", serverDir, err)
	}

	fset := token.NewFileSet()
	routes := make(map[string]string)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		filePath := filepath.Join(serverDir, name)
		fileAST, err := parser.ParseFile(fset, filePath, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filePath, err)
		}
		ast.Inspect(fileAST, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			pattern, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			matches := httpRoutePattern.FindStringSubmatch(strings.TrimSpace(pattern))
			if len(matches) != 3 {
				return true
			}
			route := matches[1] + " " + matches[2]
			pos := fset.Position(call.Pos())
			routes[route] = fmt.Sprintf("internal/server/%s:%d", name, pos.Line)
			return true
		})
	}
	return routes, nil
}

func extractDocRoutes(docsAPIDir string) (map[string]bool, map[string]string, error) {
	entries, err := os.ReadDir(docsAPIDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", docsAPIDir, err)
	}

	mentioned := make(map[string]bool)
	declared := make(map[string]string)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		filePath := filepath.Join(docsAPIDir, name)
		data, err := os.ReadFile(filePath)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", filePath, err)
		}
		rel := filepath.ToSlash(filepath.Join("docs", "api", name))
		lines := strings.Split(string(data), "\n")
		inFence := false
		fenceLang := ""

		for idx, rawLine := range lines {
			line := strings.TrimSpace(rawLine)
			if strings.HasPrefix(line, "```") {
				if inFence {
					inFence = false
					fenceLang = ""
				} else {
					inFence = true
					fenceLang = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "```")))
				}
				continue
			}

			if inFence {
				if fenceLang == "http" {
					if m := docHTTPBlockLinePattern.FindStringSubmatch(line); len(m) == 3 {
						route := m[1] + " " + m[2]
						mentioned[route] = true
						if _, exists := declared[route]; !exists {
							declared[route] = fmt.Sprintf("%s:%d", rel, idx+1)
						}
					}
				}
				continue
			}

			if m := docTableRoutePattern.FindStringSubmatch(line); len(m) == 3 {
				route := m[1] + " " + m[2]
				mentioned[route] = true
				if _, exists := declared[route]; !exists {
					declared[route] = fmt.Sprintf("%s:%d", rel, idx+1)
				}
			}

			if strings.HasPrefix(line, "#") {
				for _, m := range docInlineRoutePattern.FindAllStringSubmatch(line, -1) {
					if len(m) == 3 {
						route := m[1] + " " + m[2]
						mentioned[route] = true
						if _, exists := declared[route]; !exists {
							declared[route] = fmt.Sprintf("%s:%d", rel, idx+1)
						}
					}
				}
			}

			for _, m := range docInlineRoutePattern.FindAllStringSubmatch(line, -1) {
				if len(m) == 3 {
					mentioned[m[1]+" "+m[2]] = true
				}
			}
		}
	}

	return mentioned, declared, nil
}

func checkErrorCodes(root string) ([]string, int, error) {
	codeErrs, err := extractServerErrorCodes(filepath.Join(root, "internal", "server", "envelope.go"))
	if err != nil {
		return nil, 0, err
	}
	docErrs, err := extractDocErrorCodes(filepath.Join(root, "docs", "api", "README.md"))
	if err != nil {
		return nil, 0, err
	}

	var violations []string
	for _, code := range sortedKeys(codeErrs) {
		if _, ok := docErrs[code]; !ok {
			violations = append(violations, fmt.Sprintf("  - error code missing in docs/api/README.md: %s (defined in %s)", code, codeErrs[code]))
		}
	}
	for _, code := range sortedKeys(docErrs) {
		if _, ok := codeErrs[code]; !ok {
			violations = append(violations, fmt.Sprintf("  - stale error code in %s: %s (not defined as ErrCode* in internal/server/envelope.go)", docErrs[code], code))
		}
	}
	return violations, len(codeErrs), nil
}

func extractServerErrorCodes(envelopePath string) (map[string]string, error) {
	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, envelopePath, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", envelopePath, err)
	}

	codes := make(map[string]string)
	for _, decl := range fileAST.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if !strings.HasPrefix(ident.Name, "ErrCode") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				pos := fset.Position(ident.Pos())
				codes[val] = fmt.Sprintf("internal/server/envelope.go:%d", pos.Line)
			}
		}
	}
	return codes, nil
}

func extractDocErrorCodes(readmePath string) (map[string]string, error) {
	data, err := os.ReadFile(readmePath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", readmePath, err)
	}
	codes := make(map[string]string)
	lines := strings.Split(string(data), "\n")
	inFence := false
	for idx, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := docErrorTablePattern.FindStringSubmatch(line); len(m) == 3 {
			if _, exists := codes[m[1]]; !exists {
				codes[m[1]] = fmt.Sprintf("docs/api/README.md:%d", idx+1)
			}
		}
	}
	return codes, nil
}

func checkMarkdownLinks(root string) ([]string, int, int, error) {
	files, err := collectMarkdownFiles(root)
	if err != nil {
		return nil, 0, 0, err
	}

	var violations []string
	totalLinks := 0
	for _, filePath := range files {
		data, err := os.ReadFile(filePath)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("read %s: %w", filePath, err)
		}
		relFile, err := filepath.Rel(root, filePath)
		if err != nil {
			relFile = filePath
		}
		relFile = filepath.ToSlash(relFile)
		fileDir := filepath.Dir(filePath)

		lines := strings.Split(string(data), "\n")
		inFence := false
		for idx, rawLine := range lines {
			trimmed := strings.TrimSpace(rawLine)
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				inFence = !inFence
				continue
			}
			if inFence {
				continue
			}
			cleanLine := inlineCodePattern.ReplaceAllString(rawLine, "")
			for _, m := range mdLinkPattern.FindAllStringSubmatch(cleanLine, -1) {
				if len(m) != 2 {
					continue
				}
				target := normalizeLinkTarget(m[1])
				if target == "" {
					continue
				}
				totalLinks++
				resolved := filepath.Clean(filepath.Join(fileDir, filepath.FromSlash(target)))
				if _, err := os.Stat(resolved); err != nil {
					violations = append(violations, fmt.Sprintf("  - broken link in %s:%d -> %s", relFile, idx+1, target))
				}
			}
		}
	}
	return violations, len(files), totalLinks, nil
}

func collectMarkdownFiles(root string) ([]string, error) {
	var files []string
	for _, top := range []string{"README.md", "AGENTS.md"} {
		p := filepath.Join(root, top)
		if _, err := os.Stat(p); err == nil {
			files = append(files, p)
		}
	}
	for _, dir := range []string{"docs", ".agents"} {
		base := filepath.Join(root, dir)
		if _, err := os.Stat(base); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat %s: %w", base, err)
		}
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", base, err)
		}
	}
	sort.Strings(files)
	return files, nil
}

func normalizeLinkTarget(raw string) string {
	target := strings.TrimSpace(raw)
	if target == "" {
		return ""
	}
	if strings.HasPrefix(target, "<") && strings.HasSuffix(target, ">") {
		target = strings.TrimSpace(target[1 : len(target)-1])
	}
	if spaceIdx := strings.IndexAny(target, " \t"); spaceIdx > 0 {
		target = target[:spaceIdx]
	}
	lower := strings.ToLower(target)
	for _, prefix := range []string{"http://", "https://", "mailto:", "file://", "#"} {
		if strings.HasPrefix(lower, prefix) {
			return ""
		}
	}
	if hashIdx := strings.IndexByte(target, '#'); hashIdx >= 0 {
		target = target[:hashIdx]
	}
	if qIdx := strings.IndexByte(target, '?'); qIdx >= 0 {
		target = target[:qIdx]
	}
	return strings.TrimSpace(target)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
