// Command checkcoverage enforces Eri's tiered statement coverage thresholds
// (pkg/core >= 80%, pkg/ext & internal/{cli,server,builtin} >= 70%)
// while excluding cmd/, internal/testkit/, internal/webui/, internal/e2e/, and scripts/.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
)

const (
	modulePath    = "github.com/wax0629/eri"
	coreThreshold = 80.0
	extThreshold  = 70.0
)

type blockKey struct {
	file  string
	span  string
	stmts int
}

type tierStats struct {
	name      string
	threshold float64
	covered   int
	total     int
}

func (s tierStats) pct() float64 {
	if s.total == 0 {
		return 100.0
	}
	return float64(s.covered) * 100.0 / float64(s.total)
}

func main() {
	fileFlag := flag.String("file", "coverage.out", "path to Go coverage profile")
	flag.Parse()

	if err := runFile(*fileFlag, os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "checkcoverage failed: %v\n", err)
		os.Exit(1)
	}
}

func runFile(path string, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return evaluate(f, w)
}

func evaluate(r io.Reader, w io.Writer) error {
	blocks, err := parseProfile(r)
	if err != nil {
		return err
	}

	pkgTotals := map[string]struct{ covered, total int }{}
	coreTier := tierStats{name: "pkg/core/...", threshold: coreThreshold}
	extTier := tierStats{name: "pkg/ext & internal/{cli,server,builtin}", threshold: extThreshold}

	for key, count := range blocks {
		relPkg, ok := packageRelPath(modulePath, key.file)
		if !ok || isExcluded(relPkg, key.file) {
			continue
		}

		cur := pkgTotals[relPkg]
		cur.total += key.stmts
		if count > 0 {
			cur.covered += key.stmts
		}
		pkgTotals[relPkg] = cur

		if isCorePackage(relPkg) {
			coreTier.total += key.stmts
			if count > 0 {
				coreTier.covered += key.stmts
			}
		} else {
			extTier.total += key.stmts
			if count > 0 {
				extTier.covered += key.stmts
			}
		}
	}

	names := make([]string, 0, len(pkgTotals))
	for name := range pkgTotals {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		st := pkgTotals[name]
		pct := float64(st.covered) * 100.0 / float64(st.total)
		_, _ = fmt.Fprintf(w, "  %-32s %5.1f%% (%d/%d stmts)\n", name, pct, st.covered, st.total)
	}

	var failures []string
	for _, tier := range []tierStats{coreTier, extTier} {
		if tier.total == 0 {
			_, _ = fmt.Fprintf(w, "tier %-40s: no executable statements yet (skipped)\n", tier.name)
			continue
		}
		pct := tier.pct()
		status := "PASS"
		if pct < tier.threshold {
			status = "FAIL"
			failures = append(failures, fmt.Sprintf("%s %.1f%% < %.1f%%", tier.name, pct, tier.threshold))
		}
		_, _ = fmt.Fprintf(w, "tier %-40s: %5.1f%% (%d/%d) [min %.1f%%] %s\n",
			tier.name, pct, tier.covered, tier.total, tier.threshold, status)
	}

	if len(failures) > 0 {
		return fmt.Errorf("coverage below threshold: %s", strings.Join(failures, "; "))
	}
	return nil
}

func parseProfile(r io.Reader) (map[blockKey]int, error) {
	scanner := bufio.NewScanner(r)
	blocks := make(map[blockKey]int)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("line %d: malformed coverprofile entry %q", lineNo, line)
		}
		colonIdx := strings.LastIndex(fields[0], ":")
		if colonIdx <= 0 {
			return nil, fmt.Errorf("line %d: missing file:span separator in %q", lineNo, fields[0])
		}
		stmts, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid stmt count %q: %w", lineNo, fields[1], err)
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid hit count %q: %w", lineNo, fields[2], err)
		}
		key := blockKey{
			file:  fields[0][:colonIdx],
			span:  fields[0][colonIdx+1:],
			stmts: stmts,
		}
		if prev, exists := blocks[key]; !exists || count > prev {
			blocks[key] = count
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return blocks, nil
}

func packageRelPath(mod, filePath string) (string, bool) {
	dir := path.Dir(filePath)
	if dir == mod {
		return "", true
	}
	prefix := mod + "/"
	if strings.HasPrefix(dir, prefix) {
		return strings.TrimPrefix(dir, prefix), true
	}
	return "", false
}

func isCorePackage(relPkg string) bool {
	return relPkg == "pkg/core" || strings.HasPrefix(relPkg, "pkg/core/")
}

func isExcluded(relPkg, filePath string) bool {
	base := path.Base(filePath)
	if strings.HasSuffix(base, "_gen.go") || strings.HasSuffix(base, ".pb.go") {
		return true
	}
	for _, prefix := range []string{"cmd", "internal/testkit", "internal/webui", "internal/e2e", "scripts"} {
		if relPkg == prefix || strings.HasPrefix(relPkg, prefix+"/") {
			return true
		}
	}
	return false
}
