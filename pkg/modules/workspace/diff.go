package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/bits"
	"strings"
)

const (
	defaultDiffContextLines = 3
	maxMyersEditDistance    = 4096
	// maxMyersTraceBytes caps the backtracking snapshot memory used by Myers diff (4 MiB)
	// before falling back to a linear replacement hunk.
	maxMyersTraceBytes = 4 << 20
)

// DiffSummary captures a standard unified diff, line change counts, and a stable
// content-addressed EditDiffRef suitable for persisting in store.Action.EditDiffRef.
type DiffSummary struct {
	RelPath      string `json:"rel_path"`
	IsNewFile    bool   `json:"is_new_file"`
	AddedLines   int    `json:"added_lines"`
	RemovedLines int    `json:"removed_lines"`
	Patch        string `json:"patch"`
	EditDiffRef  string `json:"edit_diff_ref"`
}

type diffOpKind uint8

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
)

type diffOp struct {
	kind  diffOpKind
	line  string // Preserves trailing '\n' when present so newline changes participate directly in diffing.
	oldNo int
	newNo int
}

type diffHunk struct {
	start int
	end   int
}

// BuildUnifiedDiff computes a deterministic GNU/git-compatible unified diff and stable
// EditDiffRef between oldContent and newContent for relPath.
func BuildUnifiedDiff(relPath, oldContent, newContent string, isNewFile bool) DiffSummary {
	oldLines := splitLinesPreserveEnding(oldContent)
	newLines := splitLinesPreserveEnding(newContent)

	var ops []diffOp
	if isNewFile {
		ops = make([]diffOp, 0, len(newLines))
		for i, line := range newLines {
			ops = append(ops, diffOp{kind: diffInsert, line: line, newNo: i + 1})
		}
	} else {
		ops = computeDiffOps(oldLines, newLines)
	}

	added, removed := 0, 0
	for i := range ops {
		switch ops[i].kind {
		case diffInsert:
			added++
		case diffDelete:
			removed++
		}
	}

	patch := renderUnifiedPatch(relPath, ops, isNewFile)
	ref := buildEditDiffRef(relPath, oldContent, newContent, patch, isNewFile)
	return DiffSummary{
		RelPath:      relPath,
		IsNewFile:    isNewFile,
		AddedLines:   added,
		RemovedLines: removed,
		Patch:        patch,
		EditDiffRef:  ref,
	}
}

func buildEditDiffRef(relPath, oldContent, newContent, patch string, isNewFile bool) string {
	kind := "edit"
	if isNewFile {
		kind = "create"
	}
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(relPath))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ContentVersion([]byte(oldContent))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ContentVersion([]byte(newContent))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(patch))
	return fmt.Sprintf("diff:%s:%s", kind, hex.EncodeToString(h.Sum(nil))[:24])
}

func computeDiffOps(a, b []string) []diffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	aMid := a[prefix : len(a)-suffix]
	bMid := b[prefix : len(b)-suffix]

	ops := make([]diffOp, 0, len(a)+len(b))
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: diffEqual, line: a[i], oldNo: i + 1, newNo: i + 1})
	}

	midOps := myersDiff(aMid, bMid, prefix, prefix)
	ops = append(ops, midOps...)

	oldTailStart := len(a) - suffix
	newTailStart := len(b) - suffix
	for i := 0; i < suffix; i++ {
		ops = append(ops, diffOp{
			kind:  diffEqual,
			line:  a[oldTailStart+i],
			oldNo: oldTailStart + i + 1,
			newNo: newTailStart + i + 1,
		})
	}
	return ops
}

func myersDiff(a, b []string, oldBase, newBase int) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	if n == 0 {
		out := make([]diffOp, m)
		for j, line := range b {
			out[j] = diffOp{kind: diffInsert, line: line, newNo: newBase + j + 1}
		}
		return out
	}
	if m == 0 {
		out := make([]diffOp, n)
		for i, line := range a {
			out[i] = diffOp{kind: diffDelete, line: line, oldNo: oldBase + i + 1}
		}
		return out
	}

	intBytes := bits.UintSize / 8
	sliceHeaderBytes := 3 * intBytes
	maxD := min(n+m, maxMyersEditDistance)
	offset := maxD
	v := make([]int, 2*maxD+1)

	// trace[d] (for d >= 1) stores only the active diagonal window k in [-(d-1), +(d-1)]
	// from the end of step d-1, keeping memory strictly bounded by maxMyersTraceBytes.
	trace := make([][]int, 1, min(maxD+1, 64))
	traceUsedBytes := sliceHeaderBytes

	foundD := -1
	for d := 0; d <= maxD; d++ {
		if d > 0 {
			prevRadius := d - 1
			width := 2*prevRadius + 1
			nextBytes := width*intBytes + sliceHeaderBytes
			if traceUsedBytes+nextBytes > maxMyersTraceBytes {
				break
			}
			snap := make([]int, width)
			copy(snap, v[offset-prevRadius:offset+prevRadius+1])
			trace = append(trace, snap)
			traceUsedBytes += nextBytes
		}
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[k-1+offset] < v[k+1+offset]) {
				x = v[k+1+offset]
			} else {
				x = v[k-1+offset] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[k+offset] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	if foundD < 0 {
		// Edit distance or trace memory budget exceeded: emit a linear replacement block.
		out := make([]diffOp, 0, n+m)
		for i, line := range a {
			out = append(out, diffOp{kind: diffDelete, line: line, oldNo: oldBase + i + 1})
		}
		for j, line := range b {
			out = append(out, diffOp{kind: diffInsert, line: line, newNo: newBase + j + 1})
		}
		return out
	}

	rev := make([]diffOp, 0, n+m)
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prevV := trace[d]
		prevRadius := d - 1
		k := x - y
		var prevK int
		if k == -d || (k != d && prevV[k-1+prevRadius] < prevV[k+1+prevRadius]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prevV[prevK+prevRadius]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			rev = append(rev, diffOp{kind: diffEqual, line: a[x-1], oldNo: oldBase + x, newNo: newBase + y})
			x--
			y--
		}
		if x == prevX {
			rev = append(rev, diffOp{kind: diffInsert, line: b[prevY], newNo: newBase + prevY + 1})
		} else {
			rev = append(rev, diffOp{kind: diffDelete, line: a[prevX], oldNo: oldBase + prevX + 1})
		}
		x, y = prevX, prevY
	}
	for x > 0 && y > 0 {
		rev = append(rev, diffOp{kind: diffEqual, line: a[x-1], oldNo: oldBase + x, newNo: newBase + y})
		x--
		y--
	}

	// Reverse back into forward order.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func renderUnifiedPatch(relPath string, ops []diffOp, isNewFile bool) string {
	oldHeader := "--- /dev/null\n"
	if !isNewFile {
		oldHeader = fmt.Sprintf("--- %s\n", formatDiffHeaderPath("a/", relPath))
	}
	newHeader := fmt.Sprintf("+++ %s\n", formatDiffHeaderPath("b/", relPath))

	hunks := collectDiffHunks(ops, defaultDiffContextLines)
	if len(hunks) == 0 {
		if isNewFile {
			return oldHeader + newHeader
		}
		return ""
	}

	var b strings.Builder
	b.WriteString(oldHeader)
	b.WriteString(newHeader)

	writeLine := func(prefix byte, line string) {
		b.WriteByte(prefix)
		if strings.HasSuffix(line, "\n") {
			b.WriteString(line)
		} else {
			b.WriteString(line)
			b.WriteString("\n\\ No newline at end of file\n")
		}
	}

	for _, h := range hunks {
		oldStart, oldCount, newStart, newCount := hunkBounds(ops, h, isNewFile)
		_, _ = fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for i := h.start; i <= h.end; i++ {
			op := ops[i]
			switch op.kind {
			case diffEqual:
				writeLine(' ', op.line)
			case diffDelete:
				writeLine('-', op.line)
			case diffInsert:
				writeLine('+', op.line)
			}
		}
	}
	return b.String()
}

// formatDiffHeaderPath formats a unified diff header path using Git C-style quoting whenever
// the path contains tabs, quotes, backslashes, or control characters so patch tools such as
// git apply unambiguously identify the target file.
func formatDiffHeaderPath(prefix, relPath string) string {
	full := prefix + relPath
	needsQuote := false
	for i := 0; i < len(full); i++ {
		c := full[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return full
	}

	var b strings.Builder
	b.Grow(len(full) + 8)
	b.WriteByte('"')
	for i := 0; i < len(full); i++ {
		c := full[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if c < 0x20 || c == 0x7f || c >= 0x80 {
				_, _ = fmt.Fprintf(&b, "\\%03o", c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func collectDiffHunks(ops []diffOp, contextLines int) []diffHunk {
	var hunks []diffHunk
	for i := 0; i < len(ops); {
		if ops[i].kind == diffEqual {
			i++
			continue
		}
		changeStart := i
		for i < len(ops) && ops[i].kind != diffEqual {
			i++
		}
		changeEnd := i - 1
		hStart := max(0, changeStart-contextLines)
		hEnd := min(len(ops)-1, changeEnd+contextLines)
		if len(hunks) > 0 && hStart <= hunks[len(hunks)-1].end+1 {
			hunks[len(hunks)-1].end = hEnd
		} else {
			hunks = append(hunks, diffHunk{start: hStart, end: hEnd})
		}
	}
	return hunks
}

func hunkBounds(ops []diffOp, h diffHunk, isNewFile bool) (oldStart, oldCount, newStart, newCount int) {
	firstOld, firstNew := 0, 0
	for i := h.start; i <= h.end; i++ {
		switch ops[i].kind {
		case diffEqual:
			if firstOld == 0 {
				firstOld = ops[i].oldNo
			}
			if firstNew == 0 {
				firstNew = ops[i].newNo
			}
			oldCount++
			newCount++
		case diffDelete:
			if firstOld == 0 {
				firstOld = ops[i].oldNo
			}
			oldCount++
		case diffInsert:
			if firstNew == 0 {
				firstNew = ops[i].newNo
			}
			newCount++
		}
	}

	if oldCount > 0 {
		oldStart = firstOld
	} else if !isNewFile {
		oldStart = lastOldLineBefore(ops, h.start)
	}
	if newCount > 0 {
		newStart = firstNew
	} else {
		newStart = lastNewLineBefore(ops, h.start)
	}
	return oldStart, oldCount, newStart, newCount
}

func lastOldLineBefore(ops []diffOp, idx int) int {
	for i := idx - 1; i >= 0; i-- {
		if ops[i].oldNo > 0 {
			return ops[i].oldNo
		}
	}
	return 0
}

func lastNewLineBefore(ops []diffOp, idx int) int {
	for i := idx - 1; i >= 0; i-- {
		if ops[i].newNo > 0 {
			return ops[i].newNo
		}
	}
	return 0
}
