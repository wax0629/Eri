package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// SessionMetadataKeyHandoffUpToSeq is the optional sessions.metadata_json integer key
	// recording the inclusive parent-session message sequence boundary authorized for blob://
	// readback by a /handoff child session when sessions.forked_up_to_seq is 0.
	SessionMetadataKeyHandoffUpToSeq = "handoff_up_to_seq"
	// SessionMetadataKeyHandoffParentSessionID binds handoff_up_to_seq strictly to the session's
	// immediate parent_session_id so ForkSession(UpToSeq: 0) metadata copies cannot inherit
	// Handoff readback authority into an empty child fork.
	SessionMetadataKeyHandoffParentSessionID = "handoff_parent_session_id"

	maxBlobLineageDepth = 64
)

// ErrBlobMissingLocally indicates an action exists in SQLite with an externalized blob_path
// (> 64 KiB output), but the corresponding file is missing on this machine (e.g., cross-device
// continuation or external cleanup).
var ErrBlobMissingLocally = errors.New("原文仅存于原执行设备")

// ErrBlobUnavailable indicates an action exists in SQLite but has no immutable original tool
// execution output available for blob:// readback (for example pending/running/UNKNOWN actions,
// policy-blocked actions, or UNKNOWN actions resolved only with a manual note).
var ErrBlobUnavailable = errors.New("action output unavailable as immutable blob")

// BlobUnavailableError provides structured diagnostics when an action cannot be read as an
// immutable tool output blob. It unwraps to ErrBlobUnavailable.
type BlobUnavailableError struct {
	ActionID string
	State    store.ActionState
	Reason   string
}

// Error implements the error interface.
func (e *BlobUnavailableError) Error() string {
	if e == nil {
		return ErrBlobUnavailable.Error()
	}
	if e.Reason != "" {
		return fmt.Sprintf("action %q (state=%s) has no immutable original tool output: %s", e.ActionID, e.State, e.Reason)
	}
	return fmt.Sprintf("action %q (state=%s) has no immutable original tool output", e.ActionID, e.State)
}

// Unwrap allows matching with errors.Is(err, ErrBlobUnavailable).
func (e *BlobUnavailableError) Unwrap() error {
	return ErrBlobUnavailable
}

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
//   - Inline outputs (<= 64 KiB, blob_path == "") are read and paginated directly from the
//     immutable SQLite actions record (result_content) for completed ACCEPTED tool executions.
//   - Externalized outputs (> 64 KiB, blob_path != "") are read via FSBlobReader from
//     <blobsDir>/<blob_path>. If the local file is missing (for example on another device after
//     sync or after external cleanup), UnifiedBlobReader returns *BlobMissingLocallyError
//     wrapping ErrBlobMissingLocally ("原文仅存于原执行设备").
//   - When SessionID is provided and store is configured, access is strictly scoped to actions
//     belonging to SessionID or to an ancestor session within every hop's inclusive Fork/Handoff
//     sequence boundary (never bypassing session isolation via filesystem fallback).
//   - Non-terminal actions (pending, running, UNKNOWN), policy-blocked actions, and manually
//     resolved UNKNOWN actions without original execution output return *BlobUnavailableError.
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

// ReadBlob resolves action output from SQLite (<= 64 KiB) or local blob storage (> 64 KiB)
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

	sessionID := strings.TrimSpace(req.SessionID)
	if r.store != nil {
		act, err := r.store.GetAction(ctx, req.ActionID)
		if err == nil {
			if sessionID != "" {
				if authErr := r.authorizeActionAccess(ctx, sessionID, act); authErr != nil {
					return ReadBlobResult{}, authErr
				}
			}
			return r.readFromActionRecord(ctx, act, offset, limit)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return ReadBlobResult{}, fmt.Errorf("lookup action %q: %w", req.ActionID, err)
		}
		// Session-scoped lookups must never bypass SQLite authorization by falling back to FS.
		if sessionID != "" {
			return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, req.ActionID)
		}
	}

	if r.fs != nil && r.fs.dir != "" {
		return r.fs.ReadBlob(ctx, req)
	}
	return ReadBlobResult{}, fmt.Errorf("%w: blob %q not found", ErrNotFound, req.ActionID)
}

func (r *UnifiedBlobReader) authorizeActionAccess(ctx context.Context, requesterSessionID string, act store.Action) error {
	if act.SessionID == requesterSessionID {
		return nil
	}
	if act.SessionID == "" || act.MessageID == "" {
		return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
	}

	visited := map[string]struct{}{requesterSessionID: {}}
	curID := requesterSessionID
	var (
		effectiveBound int64
		hasBound       bool
	)

	for depth := 0; depth < maxBlobLineageDepth; depth++ {
		sess, err := r.store.GetSession(ctx, curID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
			}
			return fmt.Errorf("lookup session %q for blob %q: %w", curID, act.ID, err)
		}
		if sess.ParentSessionID == "" {
			return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
		}

		hopKind, hopBound := sessionParentAccessHop(sess)
		switch hopKind {
		case lineageHopFork:
			if !hasBound || hopBound < effectiveBound {
				effectiveBound = hopBound
				hasBound = true
			}
		case lineageHopHandoff:
			// Handoff resets child sequence numbering starting at seq=1 (the handoff summary
			// carrying ancestor blob:// pointers). Crossing a handoff hop requires descendant
			// forks to retain at least seq=1, and switches the coordinate space to the parent's
			// handoff_up_to_seq boundary.
			if hasBound && effectiveBound < 1 {
				return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
			}
			effectiveBound = hopBound
			hasBound = true
		default:
			return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
		}

		parentID := sess.ParentSessionID
		if parentID == act.SessionID {
			msg, err := r.store.GetMessage(ctx, act.MessageID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
				}
				return fmt.Errorf("lookup action message %q for blob %q: %w", act.MessageID, act.ID, err)
			}
			if msg.SessionID != act.SessionID || msg.Seq <= 0 || msg.Seq > effectiveBound {
				return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
			}
			return nil
		}

		if _, seen := visited[parentID]; seen {
			return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
		}
		visited[parentID] = struct{}{}
		curID = parentID
	}

	return fmt.Errorf("%w: blob %q not found", ErrNotFound, act.ID)
}

type lineageHopKind uint8

const (
	lineageHopNone lineageHopKind = iota
	lineageHopFork
	lineageHopHandoff
)

func sessionParentAccessHop(sess store.Session) (lineageHopKind, int64) {
	if sess.ForkedUpToSeq > 0 {
		return lineageHopFork, sess.ForkedUpToSeq
	}
	trimmed := bytes.TrimSpace(sess.Metadata)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
		return lineageHopNone, 0
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return lineageHopNone, 0
	}
	rawParent, ok := meta[SessionMetadataKeyHandoffParentSessionID]
	if !ok {
		return lineageHopNone, 0
	}
	var boundParent string
	if err := json.Unmarshal(rawParent, &boundParent); err != nil || strings.TrimSpace(boundParent) != sess.ParentSessionID {
		return lineageHopNone, 0
	}
	rawSeq, ok := meta[SessionMetadataKeyHandoffUpToSeq]
	if !ok {
		return lineageHopNone, 0
	}
	var seq int64
	if err := json.Unmarshal(rawSeq, &seq); err != nil || seq <= 0 {
		return lineageHopNone, 0
	}
	return lineageHopHandoff, seq
}

func (r *UnifiedBlobReader) readFromActionRecord(ctx context.Context, act store.Action, offset, limit int) (ReadBlobResult, error) {
	if !act.State.IsTerminal() {
		return ReadBlobResult{}, &BlobUnavailableError{
			ActionID: act.ID,
			State:    act.State,
			Reason:   "action has not reached a completed terminal state",
		}
	}
	if act.State == store.ActionStateBlocked {
		return ReadBlobResult{}, &BlobUnavailableError{
			ActionID: act.ID,
			State:    act.State,
			Reason:   "blocked action has no original tool execution output",
		}
	}
	if strings.TrimSpace(act.ResultMetadata["resolution_decision"]) != "" {
		return ReadBlobResult{}, &BlobUnavailableError{
			ActionID: act.ID,
			State:    act.State,
			Reason:   "manually resolved UNKNOWN action has no immutable original tool output",
		}
	}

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
