package workspace

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

type lineEndingStyle uint8

const (
	lineEndingNone lineEndingStyle = iota
	lineEndingLF
	lineEndingCRLF
)

type editMatchOutcome struct {
	newContent           string
	replacements         int
	lineEndingNormalized bool
}

// applyEditReplacement applies the tiered text-replacement policy for EditFile/EditPath (#169):
//   - Tier 1 (default): 100% strict byte-exact matching with zero unrelated byte changes.
//   - Tier 2 (only when Tier 1 finds 0 matches): CRLF/LF line-ending normalization matching that
//     maps normalized spans back to exact original byte offsets, preserves untouched regions verbatim,
//     aligns replacement line endings to the matched context / file dominant style, and preserves the
//     exact same uniqueness (including overlapping matches) and OOM size pre-check invariants.
//
// Deliberately excluded: trailing-whitespace trimming, Unicode curly-quote folding, indentation-loose
// matching, or Levenshtein fuzzy replacement, to avoid silent corruption of Markdown hard breaks,
// unified diffs, Chinese/editorial typography, Python/Makefile indentation, or golden snapshots.
func applyEditReplacement(
	oldContent, oldText, newText string,
	replaceAll bool,
	maxWriteBytes int64,
	display string,
) (editMatchOutcome, error) {
	// Tier 1: strict byte-exact match.
	if firstIdx := strings.Index(oldContent, oldText); firstIdx >= 0 {
		if replaceAll {
			matchCount := strings.Count(oldContent, oldText)
			if err := checkReplacedSizeLimit(len(oldContent), len(oldText), len(newText), matchCount, maxWriteBytes); err != nil {
				return editMatchOutcome{}, err
			}
			return editMatchOutcome{
				newContent:   strings.ReplaceAll(oldContent, oldText, newText),
				replacements: matchCount,
			}, nil
		}
		// Detect overlapping matches (e.g., OldText "aa" in "aaa") as ambiguous for single edits.
		if strings.Contains(oldContent[firstIdx+1:], oldText) {
			return editMatchOutcome{}, fmt.Errorf("%w: %s (multiple matches)", ErrEditTargetAmbiguous, display)
		}
		if err := checkReplacedSizeLimit(len(oldContent), len(oldText), len(newText), 1, maxWriteBytes); err != nil {
			return editMatchOutcome{}, err
		}
		return editMatchOutcome{
			newContent:   oldContent[:firstIdx] + newText + oldContent[firstIdx+len(oldText):],
			replacements: 1,
		}, nil
	}

	// Tier 2: CRLF/LF normalization fallback (only when Tier 1 has 0 matches).
	return applyCRLFNormalizedEdit(oldContent, oldText, newText, replaceAll, maxWriteBytes, display)
}

type normalizedLFView struct {
	text         string
	crlfNormPos  []int // Strictly ascending byte indices of '\n' in text that originated from "\r\n".
	fileDominant lineEndingStyle
	fileFirst    lineEndingStyle
}

func (v *normalizedLFView) origOffset(normIdx int) int {
	// Because crlfNormPos is strictly ascending, BinarySearch returns the exact count of
	// "\r\n" -> "\n" folds strictly preceding normIdx.
	foldedBefore, _ := slices.BinarySearch(v.crlfNormPos, normIdx)
	return normIdx + foldedBefore
}

// normalizeCRLFView folds every "\r\n" sequence into "\n" while leaving standalone '\r' and '\n'
// untouched, recording the normalized positions of folded CRLFs for exact byte-span back-mapping
// and capturing the file's dominant and first-seen line ending styles in a single pass.
func normalizeCRLFView(s string) normalizedLFView {
	var (
		b           strings.Builder
		crlfNormPos []int
		crlfCount   int
		lfOnlyCount int
		first       = lineEndingNone
	)
	b.Grow(len(s))

	for pos := 0; pos < len(s); {
		nl := strings.IndexByte(s[pos:], '\n')
		if nl < 0 {
			b.WriteString(s[pos:])
			break
		}
		absNL := pos + nl
		if absNL > pos && s[absNL-1] == '\r' {
			if first == lineEndingNone {
				first = lineEndingCRLF
			}
			crlfCount++
			b.WriteString(s[pos : absNL-1])
			crlfNormPos = append(crlfNormPos, b.Len())
			b.WriteByte('\n')
		} else {
			if first == lineEndingNone {
				first = lineEndingLF
			}
			lfOnlyCount++
			b.WriteString(s[pos : absNL+1])
		}
		pos = absNL + 1
	}

	dominant := lineEndingNone
	switch {
	case crlfCount > lfOnlyCount:
		dominant = lineEndingCRLF
	case lfOnlyCount > crlfCount:
		dominant = lineEndingLF
	}

	return normalizedLFView{
		text:         b.String(),
		crlfNormPos:  crlfNormPos,
		fileDominant: dominant,
		fileFirst:    first,
	}
}

func dominantLineEnding(s string) lineEndingStyle {
	var crlfCount, lfOnlyCount int
	for pos := 0; pos < len(s); {
		nl := strings.IndexByte(s[pos:], '\n')
		if nl < 0 {
			break
		}
		absNL := pos + nl
		if absNL > pos && s[absNL-1] == '\r' {
			crlfCount++
		} else {
			lfOnlyCount++
		}
		pos = absNL + 1
	}
	switch {
	case crlfCount > lfOnlyCount:
		return lineEndingCRLF
	case lfOnlyCount > crlfCount:
		return lineEndingLF
	default:
		return lineEndingNone
	}
}

// resolveMatchUsesCRLF chooses the replacement line-ending style for a matched original span:
//  1. Dominant style within the matched original span itself (preserves local style in mixed files);
//  2. Dominant style of the whole file when the matched span is tied;
//  3. First-seen line ending in the whole file, defaulting to LF.
func resolveMatchUsesCRLF(matchedOrig string, fileDominant, fileFirst lineEndingStyle) bool {
	if matchDominant := dominantLineEnding(matchedOrig); matchDominant != lineEndingNone {
		return matchDominant == lineEndingCRLF
	}
	if fileDominant != lineEndingNone {
		return fileDominant == lineEndingCRLF
	}
	return fileFirst == lineEndingCRLF
}

func formatReplacementLineEnding(normNew string, useCRLF bool) string {
	if !useCRLF {
		return normNew
	}
	return strings.ReplaceAll(normNew, "\n", "\r\n")
}

func applyCRLFNormalizedEdit(
	oldContent, oldText, newText string,
	replaceAll bool,
	maxWriteBytes int64,
	display string,
) (editMatchOutcome, error) {
	// Fast exit:
	//  1. Folding "\r\n" -> "\n" cannot introduce a match for a single-line old_text without '\n'
	//     after Tier 1 missed (every '\n'-free substring of the folded view already exists verbatim
	//     in oldContent), so short-circuit with zero allocations before scanning oldContent.
	//  2. When neither old_text nor oldContent contains "\r\n", CRLF normalization is an identity
	//     transform, so Tier 2 is guaranteed to find 0 matches with zero extra allocations.
	if strings.IndexByte(oldText, '\n') < 0 || (!strings.Contains(oldText, "\r\n") && !strings.Contains(oldContent, "\r\n")) {
		return editMatchOutcome{}, fmt.Errorf("%w: %s", ErrEditTargetNotFound, display)
	}

	normOld := strings.ReplaceAll(oldText, "\r\n", "\n")
	normNew := strings.ReplaceAll(newText, "\r\n", "\n")
	// If old_text and new_text differ only in line endings, the caller explicitly requested a
	// line-ending edit; since Tier 1 did not find the exact old_text, refuse a no-op fallback.
	if normOld == normNew {
		return editMatchOutcome{}, fmt.Errorf("%w: %s", ErrEditTargetNotFound, display)
	}

	view := normalizeCRLFView(oldContent)
	normFirst := strings.Index(view.text, normOld)
	if normFirst < 0 {
		return editMatchOutcome{}, fmt.Errorf("%w: %s", ErrEditTargetNotFound, display)
	}

	lfReplLen := int64(len(normNew))
	crlfReplLen := lfReplLen + int64(strings.Count(normNew, "\n"))

	if !replaceAll {
		// Preserve overlapping-match ambiguity detection (e.g., "a\na\n" in "a\r\na\r\na\r\n").
		if strings.Contains(view.text[normFirst+1:], normOld) {
			return editMatchOutcome{}, fmt.Errorf("%w: %s (multiple matches)", ErrEditTargetAmbiguous, display)
		}
		origStart := view.origOffset(normFirst)
		origEnd := view.origOffset(normFirst + len(normOld))
		useCRLF := resolveMatchUsesCRLF(oldContent[origStart:origEnd], view.fileDominant, view.fileFirst)
		replLen := lfReplLen
		if useCRLF {
			replLen = crlfReplLen
		}
		if err := checkSingleReplacementLimit(len(oldContent), origEnd-origStart, replLen, maxWriteBytes); err != nil {
			return editMatchOutcome{}, err
		}
		replacement := formatReplacementLineEnding(normNew, useCRLF)
		return editMatchOutcome{
			newContent:           oldContent[:origStart] + replacement + oldContent[origEnd:],
			replacements:         1,
			lineEndingNormalized: true,
		}, nil
	}

	// ReplaceAll pass 1: count non-overlapping matches and compute the exact final byte length
	// before allocating replacement strings or output buffers (OOM pre-check).
	finalLen := int64(len(oldContent))
	matchCount := 0
	crlfCursor := 0
	advanceOrig := func(normIdx int) int {
		for crlfCursor < len(view.crlfNormPos) && view.crlfNormPos[crlfCursor] < normIdx {
			crlfCursor++
		}
		return normIdx + crlfCursor
	}

	needLF, needCRLF := false, false
	for pos := 0; pos <= len(view.text)-len(normOld); {
		rel := strings.Index(view.text[pos:], normOld)
		if rel < 0 {
			break
		}
		normStart := pos + rel
		normEnd := normStart + len(normOld)
		origStart := advanceOrig(normStart)
		origEnd := advanceOrig(normEnd)

		replLen := lfReplLen
		if resolveMatchUsesCRLF(oldContent[origStart:origEnd], view.fileDominant, view.fileFirst) {
			replLen = crlfReplLen
			needCRLF = true
		} else {
			needLF = true
		}

		delta := replLen - int64(origEnd-origStart)
		if delta > 0 && finalLen > math.MaxInt64-delta {
			return editMatchOutcome{}, fmt.Errorf("%w: edited content exceeds limit (%d bytes)", ErrFileTooLarge, maxWriteBytes)
		}
		finalLen += delta
		// emittedSoFar equals the exact bytes already committed up to origEnd; since remaining
		// bytes can never be negative, exceeding maxWriteBytes here guarantees finalLen > maxWriteBytes.
		emittedSoFar := finalLen - int64(len(oldContent)-origEnd)
		if emittedSoFar > maxWriteBytes {
			return editMatchOutcome{}, fmt.Errorf("%w: edited content exceeds limit (%d bytes)", ErrFileTooLarge, maxWriteBytes)
		}
		matchCount++
		pos = normEnd
	}
	if finalLen > maxWriteBytes || finalLen > int64(math.MaxInt) {
		return editMatchOutcome{}, fmt.Errorf("%w: edited content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, finalLen, maxWriteBytes)
	}

	// ReplaceAll pass 2: emit untouched original slices verbatim and insert style-aligned replacements.
	var lfRepl, crlfRepl string
	if needLF {
		lfRepl = normNew
	}
	if needCRLF {
		crlfRepl = strings.ReplaceAll(normNew, "\n", "\r\n")
	}

	var b strings.Builder
	b.Grow(int(finalLen))
	crlfCursor = 0
	prevOrigEnd := 0
	for pos := 0; pos <= len(view.text)-len(normOld); {
		rel := strings.Index(view.text[pos:], normOld)
		if rel < 0 {
			break
		}
		normStart := pos + rel
		normEnd := normStart + len(normOld)
		origStart := advanceOrig(normStart)
		origEnd := advanceOrig(normEnd)

		b.WriteString(oldContent[prevOrigEnd:origStart])
		if resolveMatchUsesCRLF(oldContent[origStart:origEnd], view.fileDominant, view.fileFirst) {
			b.WriteString(crlfRepl)
		} else {
			b.WriteString(lfRepl)
		}
		prevOrigEnd = origEnd
		pos = normEnd
	}
	b.WriteString(oldContent[prevOrigEnd:])

	return editMatchOutcome{
		newContent:           b.String(),
		replacements:         matchCount,
		lineEndingNormalized: true,
	}, nil
}

func checkSingleReplacementLimit(baseLen, oldLen int, newLen, maxWriteBytes int64) error {
	base := int64(baseLen)
	delta := newLen - int64(oldLen)
	if delta > 0 && (base > math.MaxInt64-delta || base+delta > maxWriteBytes) {
		return fmt.Errorf("%w: edited content exceeds limit (%d bytes)", ErrFileTooLarge, maxWriteBytes)
	}
	finalLen := base + delta
	if finalLen > maxWriteBytes {
		return fmt.Errorf("%w: edited content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, finalLen, maxWriteBytes)
	}
	return nil
}

// checkReplacedSizeLimit verifies that replacing count occurrences of oldLen with newLen
// in a string of baseLen bytes does not exceed maxWriteBytes, without risking integer overflow.
func checkReplacedSizeLimit(baseLen, oldLen, newLen, count int, maxWriteBytes int64) error {
	base := int64(baseLen)
	delta := int64(newLen) - int64(oldLen)
	if delta > 0 {
		avail := maxWriteBytes - base
		if avail < 0 || int64(count) > avail/delta {
			return fmt.Errorf("%w: edited content exceeds limit (%d bytes)", ErrFileTooLarge, maxWriteBytes)
		}
		return nil
	}
	finalLen := base + int64(count)*delta
	if finalLen > maxWriteBytes {
		return fmt.Errorf("%w: edited content (%d bytes) exceeds limit (%d bytes)", ErrFileTooLarge, finalLen, maxWriteBytes)
	}
	return nil
}
