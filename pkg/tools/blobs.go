package tools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultBlobReadLimit is the default line limit per ReadBlob call when req.Limit <= 0.
	DefaultBlobReadLimit = 200
	// DefaultBlobReadMaxBytes bounds each ReadBlob payload (48 KiB) so read responses
	// stay comfortably below core.DefaultInlineActionResultBytes (64 KiB) with headers.
	DefaultBlobReadMaxBytes = 48 << 10
)

// BlobReaderOption configures an FSBlobReader.
type BlobReaderOption func(*FSBlobReader)

// WithBlobDefaultLimit overrides the default line limit used when ReadBlobRequest.Limit <= 0.
func WithBlobDefaultLimit(limit int) BlobReaderOption {
	return func(r *FSBlobReader) {
		if limit > 0 {
			r.defaultLimit = limit
		}
	}
}

// WithBlobMaxBytes overrides the maximum response bytes collected per ReadBlob call.
func WithBlobMaxBytes(maxBytes int) BlobReaderOption {
	return func(r *FSBlobReader) {
		if maxBytes > 0 {
			r.maxBytes = maxBytes
		}
	}
}

// FSBlobReader implements BlobReader over <HomeDir>/blobs/<action_id>.txt using
// Go 1.24 os.OpenRoot for kernel-enforced directory confinement and symlink safety.
// It is safe for concurrent use.
type FSBlobReader struct {
	dir          string
	defaultLimit int
	maxBytes     int
}

// NewFSBlobReader creates a read-only FSBlobReader rooted at blobsDir.
func NewFSBlobReader(blobsDir string, opts ...BlobReaderOption) *FSBlobReader {
	r := &FSBlobReader{
		dir:          strings.TrimSpace(blobsDir),
		defaultLimit: DefaultBlobReadLimit,
		maxBytes:     DefaultBlobReadMaxBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// ReadBlob reads a bounded line slice from <blobsDir>/<action_id>.txt.
func (r *FSBlobReader) ReadBlob(ctx context.Context, req ReadBlobRequest) (ReadBlobResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ReadBlobResult{}, err
	}
	if r == nil || r.dir == "" {
		return ReadBlobResult{}, fmt.Errorf("%w: blob storage directory is not configured", ErrCapabilityUnavailable)
	}
	if err := ValidateBlobActionID(req.ActionID); err != nil {
		return ReadBlobResult{}, err
	}
	if req.Offset < 0 {
		return ReadBlobResult{}, fmt.Errorf("%w: offset must be >= 1, got %d", ErrInvalidResourceTarget, req.Offset)
	}
	if req.Limit < 0 {
		return ReadBlobResult{}, fmt.Errorf("%w: limit must be >= 1, got %d", ErrInvalidResourceTarget, req.Limit)
	}

	offset := req.Offset
	if offset == 0 {
		offset = 1
	}
	limit := req.Limit
	if limit == 0 {
		limit = r.defaultLimit
	}

	root, err := os.OpenRoot(r.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, req.ActionID)
		}
		return ReadBlobResult{}, fmt.Errorf("open blobs root: %w", err)
	}
	defer func() { _ = root.Close() }()

	fileName := req.ActionID + ".txt"
	f, err := root.Open(fileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, req.ActionID)
		}
		return ReadBlobResult{}, fmt.Errorf("open blob %q: %w", req.ActionID, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return ReadBlobResult{}, fmt.Errorf("stat blob %q: %w", req.ActionID, err)
	}
	if info.IsDir() {
		return ReadBlobResult{}, fmt.Errorf("%w: blob %q is a directory", ErrInvalidResourceTarget, req.ActionID)
	}

	return readBoundedBlobLines(ctx, f, req.ActionID, info.Size(), offset, limit, r.maxBytes)
}

func readBoundedBlobLines(ctx context.Context, src io.Reader, actionID string, totalBytes int64, offset, limit, maxBytes int) (ReadBlobResult, error) {
	br := bufio.NewReader(src)
	var (
		buf           strings.Builder
		totalLines    int
		startLine     int
		endLine       int
		linesTaken    int
		truncated     bool
		byteTruncated bool
	)

	for {
		if totalLines%256 == 0 {
			if err := ctx.Err(); err != nil {
				return ReadBlobResult{}, err
			}
		}

		nextLineNo := totalLines + 1
		wantCollect := nextLineNo >= offset && !byteTruncated && linesTaken < limit
		sepLen := 0
		if linesTaken > 0 {
			sepLen = 1
		}
		remaining := maxBytes - buf.Len() - sepLen

		captureCap := 0
		if wantCollect && remaining > 0 {
			captureCap = remaining
		}
		lineText, exceededCap, hasLine, err := readLineBounded(br, captureCap)
		if err != nil {
			return ReadBlobResult{}, fmt.Errorf("read blob %q: %w", actionID, err)
		}
		if !hasLine {
			break
		}
		totalLines++

		if !wantCollect {
			if totalLines >= offset {
				truncated = true
			}
			continue
		}

		if remaining <= 0 && linesTaken > 0 {
			truncated = true
			byteTruncated = true
			continue
		}

		if exceededCap {
			if linesTaken == 0 {
				buf.WriteString(lineText)
				startLine = totalLines
				endLine = totalLines
				linesTaken = 1
			}
			truncated = true
			byteTruncated = true
			continue
		}

		if linesTaken == 0 {
			startLine = totalLines
		} else {
			buf.WriteByte('\n')
		}
		buf.WriteString(lineText)
		endLine = totalLines
		linesTaken++
	}

	nextOffset := 0
	if endLine > 0 && endLine < totalLines {
		truncated = true
		nextOffset = endLine + 1
	}

	return ReadBlobResult{
		ActionID:   actionID,
		Content:    buf.String(),
		StartLine:  startLine,
		EndLine:    endLine,
		TotalLines: totalLines,
		TotalBytes: totalBytes,
		Truncated:  truncated,
		NextOffset: nextOffset,
	}, nil
}

// readLineBounded reads one logical line from br without retaining bytes beyond captureCap.
// It strips a single trailing '\n' (and optional preceding '\r') and reports exceededCap
// when the line length exceeds captureCap.
func readLineBounded(br *bufio.Reader, captureCap int) (text string, exceededCap bool, hasLine bool, err error) {
	var collected []byte
	for {
		chunk, isPrefix, readErr := br.ReadLine()
		if errors.Is(readErr, io.EOF) {
			if !hasLine && len(chunk) == 0 {
				return "", false, false, nil
			}
		} else if readErr != nil {
			return "", false, false, readErr
		}
		hasLine = true

		if captureCap > 0 && !exceededCap {
			if len(collected)+len(chunk) > captureCap {
				need := captureCap - len(collected)
				if need > 0 {
					collected = append(collected, chunk[:need]...)
				}
				exceededCap = true
			} else {
				collected = append(collected, chunk...)
			}
		} else if captureCap == 0 && len(chunk) > 0 {
			exceededCap = true
		}

		if !isPrefix || errors.Is(readErr, io.EOF) {
			break
		}
	}
	if exceededCap && len(collected) > 0 {
		collected = trimIncompleteUTF8Tail(collected)
	}
	return string(collected), exceededCap, true, nil
}

// trimIncompleteUTF8Tail removes a trailing truncated multi-byte UTF-8 sequence
// caused by slicing at a byte budget boundary.
func trimIncompleteUTF8Tail(b []byte) []byte {
	start := len(b) - 1
	for steps := 0; start > 0 && steps < utf8.UTFMax-1 && !utf8.RuneStart(b[start]); steps++ {
		start--
	}
	if !utf8.FullRune(b[start:]) {
		return b[:start]
	}
	return b
}
