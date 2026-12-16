package web

import (
	"strings"
	"unicode/utf8"
)

type pageSlice struct {
	content          string
	startLine        int
	endLine          int
	totalLines       int
	nextOffset       int
	truncated        bool
	wrappedLongLines bool
}

// sliceTextLines paginates extracted text by 1-based offset/limit within maxBytes.
// Any physical line longer than maxBytes is softly wrapped at UTF-8 rune boundaries into
// sequential chunks so callers can resume losslessly via NextOffset without splitting runes
// or dropping unread line tails.
func sliceTextLines(text string, offset, limit, maxBytes int) pageSlice {
	if text == "" {
		return pageSlice{}
	}
	lines, wrapped := splitWrappedLinesPreserveEnding(text, maxBytes)
	totalLines := len(lines)
	if offset > totalLines {
		return pageSlice{
			totalLines:       totalLines,
			wrappedLongLines: wrapped,
		}
	}

	startIdx := offset - 1
	endIdx := startIdx + min(limit, totalLines-startIdx)

	var b strings.Builder
	actualEnd := startIdx
	for i := startIdx; i < endIdx; i++ {
		line := lines[i]
		if b.Len() > 0 && b.Len()+len(line) > maxBytes {
			break
		}
		b.WriteString(line)
		actualEnd = i + 1
	}

	truncated := actualEnd < totalLines
	nextOffset := 0
	if truncated && actualEnd > 0 {
		nextOffset = actualEnd + 1
	}
	return pageSlice{
		content:          b.String(),
		startLine:        offset,
		endLine:          actualEnd,
		totalLines:       totalLines,
		nextOffset:       nextOffset,
		truncated:        truncated,
		wrappedLongLines: wrapped,
	}
}

func splitWrappedLinesPreserveEnding(s string, maxBytes int) ([]string, bool) {
	rawLines := splitLinesPreserveEnding(s)
	if maxBytes <= 0 {
		return rawLines, false
	}
	var (
		out     []string
		wrapped bool
	)
	for _, line := range rawLines {
		if len(line) <= maxBytes {
			out = append(out, line)
			continue
		}
		wrapped = true
		rem := line
		for len(rem) > maxBytes {
			cut := utf8SafeCut(rem, maxBytes)
			out = append(out, rem[:cut])
			rem = rem[cut:]
		}
		if len(rem) > 0 {
			out = append(out, rem)
		}
	}
	return out, wrapped
}

func splitLinesPreserveEnding(s string) []string {
	var lines []string
	for len(s) > 0 {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			lines = append(lines, s)
			break
		}
		lines = append(lines, s[:idx+1])
		s = s[idx+1:]
	}
	return lines
}

// utf8SafeCut returns the largest UTF-8 rune-aligned prefix length <= maxBytes, always
// advancing at least one rune so splitting makes strict forward progress even when maxBytes
// is smaller than a single multi-byte rune.
func utf8SafeCut(s string, maxBytes int) int {
	if len(s) <= maxBytes {
		return len(s)
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		_, size := utf8.DecodeRuneInString(s)
		return size
	}
	return n
}
