package tools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/store"
)

// ErrBlobMissingLocally indicates an action exists in SQLite with an externalized blob_path
// (>= 64 KiB output), but the corresponding file is missing on this machine (e.g., cross-device
// continuation or external cleanup).
var ErrBlobMissingLocally = errors.New("原文仅存于原执行设备")

// BlobMissingLocallyError provides structured diagnostics when an externalized action blob file
// is absent locally. It unwraps to both ErrBlobMissingLocally and ErrNotFound.
type BlobMissingLocallyError struct {
	ActionID string
	BlobPath string
}

// Error returns a clear diagnostic message explicitly noting that the original output only exists
// on the original execution device.
func (e *BlobMissingLocallyError) Error() string {
	if e == nil {
		return ErrBlobMissingLocally.Error()
	}
	if e.BlobPath != "" {
		return fmt.Sprintf("action %q 的外置输出文件 %q 在本机缺失：原文仅存于原执行设备（或已被本机清理）", e.ActionID, e.BlobPath)
	}
	return fmt.Sprintf("action %q 的外置输出文件在本机缺失：原文仅存于原执行设备（或已被本机清理）", e.ActionID)
}

// Unwrap allows matching with errors.Is(err, ErrBlobMissingLocally) and errors.Is(err, ErrNotFound).
func (e *BlobMissingLocallyError) Unwrap() []error {
	return []error{ErrBlobMissingLocally, ErrNotFound}
}

const (
	// DefaultBlobReadLimit is the default line/chunk limit per ReadBlob call when req.Limit == 0.
	DefaultBlobReadLimit = 200
	// DefaultBlobReadMaxBytes bounds each ReadBlob payload (48 KiB) so read responses
	// stay comfortably below core.DefaultInlineActionResultBytes (64 KiB) with headers.
	DefaultBlobReadMaxBytes = 48 << 10
)

// BlobReaderOption configures an FSBlobReader.
type BlobReaderOption func(*FSBlobReader)

// WithBlobDefaultLimit overrides the default line/chunk limit used when ReadBlobRequest.Limit == 0.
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
// Physical lines exceeding maxBytes are automatically wrapped at UTF-8 rune boundaries
// into sequential chunks so oversized single-line outputs remain 100% readable via offset.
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

// ReadBlob reads a bounded line/chunk slice from <blobsDir>/<action_id>.txt.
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

	return r.readBlobFile(ctx, req.ActionID, req.ActionID+".txt", offset, limit)
}

func (r *FSBlobReader) readBlobFile(ctx context.Context, actionID, fileName string, offset, limit int) (ReadBlobResult, error) {
	if r == nil || r.dir == "" {
		return ReadBlobResult{}, fmt.Errorf("%w: blob storage directory is not configured", ErrCapabilityUnavailable)
	}
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, actionID)
		}
		return ReadBlobResult{}, fmt.Errorf("open blobs root: %w", err)
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(fileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, actionID)
		}
		return ReadBlobResult{}, fmt.Errorf("open blob %q: %w", actionID, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return ReadBlobResult{}, fmt.Errorf("stat blob %q: %w", actionID, err)
	}
	if info.IsDir() {
		return ReadBlobResult{}, fmt.Errorf("%w: blob %q is a directory", ErrInvalidResourceTarget, actionID)
	}

	return readBoundedBlobLines(ctx, f, actionID, info.Size(), offset, limit, r.maxBytes)
}

// UnifiedBlobReader implements BlobReader across both Eri action output storage tiers:
//   - Inline outputs (< 64 KiB, blob_path == "") are read and paginated directly from the
//     immutable SQLite actions record (result_content, falling back to error_message/result_summary).
//   - Externalized outputs (>= 64 KiB, blob_path != "") are read via FSBlobReader from
//     <blobsDir>/<blob_path>. If the local file is missing (for example on another device after
//     sync or after external cleanup), UnifiedBlobReader returns *BlobMissingLocallyError
//     wrapping ErrBlobMissingLocally ("原文仅存于原执行设备").
//   - If an action ID is not present in SQLite (or store is nil), it falls back to FSBlobReader.
//
// It is safe for concurrent use.
type UnifiedBlobReader struct {
	store        *store.Store
	fs           *FSBlobReader
	defaultLimit int
	maxBytes     int
}

// NewUnifiedBlobReader constructs a UnifiedBlobReader backed by st for inline DB records
// and blobsDir (via FSBlobReader) for externalized local blob files.
func NewUnifiedBlobReader(st *store.Store, blobsDir string, opts ...BlobReaderOption) *UnifiedBlobReader {
	fsReader := NewFSBlobReader(blobsDir, opts...)
	return &UnifiedBlobReader{
		store:        st,
		fs:           fsReader,
		defaultLimit: fsReader.defaultLimit,
		maxBytes:     fsReader.maxBytes,
	}
}

// ReadBlob resolves action output from SQLite (< 64 KiB) or local blob storage (>= 64 KiB)
// and returns a bounded, UTF-8-safe paginated slice.
func (r *UnifiedBlobReader) ReadBlob(ctx context.Context, req ReadBlobRequest) (ReadBlobResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ReadBlobResult{}, err
	}
	if r == nil || (r.store == nil && (r.fs == nil || r.fs.dir == "")) {
		return ReadBlobResult{}, fmt.Errorf("%w: unified blob reader is not configured", ErrCapabilityUnavailable)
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

	if r.store != nil {
		act, err := r.store.GetAction(ctx, req.ActionID)
		if err == nil {
			return r.readFromActionRecord(ctx, act, offset, limit)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return ReadBlobResult{}, fmt.Errorf("lookup action %q: %w", req.ActionID, err)
		}
	}

	if r.fs != nil && r.fs.dir != "" {
		return r.fs.ReadBlob(ctx, req)
	}
	return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, req.ActionID)
}

func (r *UnifiedBlobReader) readFromActionRecord(ctx context.Context, act store.Action, offset, limit int) (ReadBlobResult, error) {
	if blobPath := strings.TrimSpace(act.BlobPath); blobPath != "" {
		if !isSafeSingleBlobFileName(blobPath) {
			return ReadBlobResult{}, fmt.Errorf("%w: unsafe action blob_path %q", ErrInvalidResourceTarget, blobPath)
		}
		if r.fs == nil || r.fs.dir == "" {
			return ReadBlobResult{}, &BlobMissingLocallyError{ActionID: act.ID, BlobPath: blobPath}
		}
		res, err := r.fs.readBlobFile(ctx, act.ID, blobPath, offset, limit)
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist) {
				return ReadBlobResult{}, &BlobMissingLocallyError{ActionID: act.ID, BlobPath: blobPath}
			}
			return ReadBlobResult{}, err
		}
		return res, nil
	}

	content := act.ResultContent
	if content == "" {
		if !act.State.IsTerminal() && act.ErrorMessage == "" && act.ResultSummary == "" {
			return ReadBlobResult{}, fmt.Errorf("%w: action %q has no completed output (state=%s)", ErrNotFound, act.ID, act.State)
		}
		if act.ResultIsError {
			content = act.ErrorMessage
		} else {
			content = act.ResultSummary
		}
	}
	return readBoundedBlobLines(ctx, strings.NewReader(content), act.ID, int64(len(content)), offset, limit, r.maxBytes)
}

func isSafeSingleBlobFileName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name
}

func readBoundedBlobLines(ctx context.Context, src io.Reader, actionID string, totalBytes int64, offset, limit, maxBytes int) (ReadBlobResult, error) {
	scanner := newBlobChunkReader(src, maxBytes)
	var (
		buf               strings.Builder
		totalLines        int
		startLine         int
		endLine           int
		linesTaken        int
		truncated         bool
		pageFull          bool
		wrappedLongLines  bool
		lastHasMoreOfLine bool
	)

	for {
		if totalLines%256 == 0 {
			if err := ctx.Err(); err != nil {
				return ReadBlobResult{}, err
			}
		}

		chunk, wrapped, hasMoreOfLine, hasChunk, err := scanner.next()
		if err != nil {
			return ReadBlobResult{}, fmt.Errorf("read blob %q: %w", actionID, err)
		}
		if !hasChunk {
			break
		}
		totalLines++
		if wrapped {
			wrappedLongLines = true
		}

		if totalLines < offset {
			continue
		}
		if pageFull || linesTaken >= limit {
			truncated = true
			continue
		}

		// Do not join a continuation chunk onto an unfinished wrapped line with '\n',
		// so single-line payloads (such as compact JSON) reconstruct without synthetic newlines.
		if linesTaken > 0 && lastHasMoreOfLine {
			truncated = true
			pageFull = true
			continue
		}

		sepLen := 0
		if linesTaken > 0 {
			sepLen = 1
		}
		if linesTaken > 0 && buf.Len()+sepLen+len(chunk) > maxBytes {
			truncated = true
			pageFull = true
			continue
		}

		if linesTaken == 0 {
			startLine = totalLines
		} else {
			buf.WriteByte('\n')
		}
		buf.WriteString(chunk)
		endLine = totalLines
		linesTaken++
		lastHasMoreOfLine = hasMoreOfLine
	}

	nextOffset := 0
	if endLine > 0 && endLine < totalLines {
		truncated = true
		nextOffset = endLine + 1
	}

	return ReadBlobResult{
		ActionID:         actionID,
		Content:          buf.String(),
		StartLine:        startLine,
		EndLine:          endLine,
		TotalLines:       totalLines,
		TotalBytes:       totalBytes,
		Truncated:        truncated,
		NextOffset:       nextOffset,
		WrappedLongLines: wrappedLongLines,
	}, nil
}

// blobChunkReader streams logical lines from a reader while softly wrapping any physical line
// longer than maxBytes into sequential UTF-8-safe chunks using O(maxBytes) memory.
type blobChunkReader struct {
	br        *bufio.Reader
	maxBytes  int
	pending   []byte
	inLine    bool
	continued bool
	eof       bool
}

func newBlobChunkReader(r io.Reader, maxBytes int) *blobChunkReader {
	return &blobChunkReader{
		br:       bufio.NewReader(r),
		maxBytes: maxBytes,
	}
}

func (r *blobChunkReader) next() (chunk string, wrapped bool, hasMoreOfLine bool, ok bool, err error) {
	if !r.inLine && len(r.pending) == 0 {
		if r.eof {
			return "", false, false, false, nil
		}
		line, isPrefix, readErr := r.br.ReadLine()
		if errors.Is(readErr, io.EOF) {
			r.eof = true
			if len(line) == 0 {
				return "", false, false, false, nil
			}
		} else if readErr != nil {
			return "", false, false, false, readErr
		}
		r.pending = append(r.pending[:0], line...)
		r.inLine = isPrefix
		r.continued = false
		if len(r.pending) == 0 && !r.inLine {
			return "", false, false, true, nil
		}
	}

	for r.inLine && len(r.pending) <= r.maxBytes {
		more, isPrefix, readErr := r.br.ReadLine()
		switch {
		case errors.Is(readErr, io.EOF):
			r.eof = true
			r.inLine = false
		case readErr != nil:
			return "", false, false, false, readErr
		default:
			r.inLine = isPrefix
		}
		r.pending = append(r.pending, more...)
	}

	if len(r.pending) <= r.maxBytes && !r.inLine {
		out := string(r.pending)
		wasWrapped := r.continued
		r.pending = r.pending[:0]
		r.continued = false
		return out, wasWrapped, false, true, nil
	}

	cut := utf8SafeCut(r.pending, r.maxBytes)
	out := string(r.pending[:cut])
	n := copy(r.pending, r.pending[cut:])
	r.pending = r.pending[:n]
	r.continued = true
	return out, true, true, true, nil
}

// utf8SafeCut returns the largest cut <= limit that does not split a multi-byte UTF-8 rune,
// always advancing by at least one rune/byte so scanning makes strict forward progress.
func utf8SafeCut(b []byte, limit int) int {
	if len(b) <= limit {
		return len(b)
	}
	trimmed := trimIncompleteUTF8Tail(b[:limit])
	if len(trimmed) > 0 {
		return len(trimmed)
	}
	_, size := utf8.DecodeRune(b)
	if size <= 0 {
		return 1
	}
	return size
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
