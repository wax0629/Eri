package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// AttachmentURIScheme is the canonical URI scheme for local content-addressed attachments.
	AttachmentURIScheme = "eri-attachment"
	// AttachmentURIPrefix is the canonical prefix for local content-addressed attachment URIs.
	AttachmentURIPrefix = AttachmentURIScheme + "://"
	// MaxAttachmentBytes is the hard per-attachment size limit (10 MiB).
	MaxAttachmentBytes int64 = 10 * 1024 * 1024
	// MaxMessageMediaBlocks is the maximum number of media blocks permitted in a single user input.
	MaxMessageMediaBlocks = 5

	attachmentDirPerm    = 0o700
	attachmentFilePerm   = 0o600
	attachmentIDHexLen   = 64
	attachmentSniffBytes = 512
	attachmentCopyBuf    = 32 * 1024
)

var (
	// ErrUnsupportedMediaFormat indicates an attachment failed raster MIME or magic-byte validation.
	ErrUnsupportedMediaFormat = errors.New("unsupported media format")
	// ErrAttachmentTooLarge indicates an attachment exceeded the maximum allowed byte size.
	ErrAttachmentTooLarge = errors.New("attachment exceeds maximum size")
	// ErrImageInputUnsupported indicates the session's active model does not accept image inputs.
	ErrImageInputUnsupported = errors.New("current model does not support image input")
)

type attachmentFormat struct {
	mime string
	ext  string
}

var allowedAttachmentFormats = []attachmentFormat{
	{mime: "image/png", ext: ".png"},
	{mime: "image/jpeg", ext: ".jpg"},
	{mime: "image/webp", ext: ".webp"},
	{mime: "image/gif", ext: ".gif"},
}

// AttachmentMeta describes a persisted content-addressed image attachment.
type AttachmentMeta struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	MIME      string `json:"mime"`
	SizeBytes int64  `json:"size_bytes"`
}

// AttachmentReader reads persisted image attachments by canonical SHA-256 ID.
type AttachmentReader interface {
	Read(ctx context.Context, id string) ([]byte, AttachmentMeta, error)
}

// AttachmentStore manages content-addressed local raster image attachments under a confined root directory.
type AttachmentStore struct {
	dir      string
	maxBytes int64
}

// NewAttachmentStore validates dir and constructs a confined content-addressed AttachmentStore.
func NewAttachmentStore(dir string) (*AttachmentStore, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: attachment directory is empty", ErrInvalidConfig)
	}
	absDir, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return nil, fmt.Errorf("%w: resolve attachment directory: %w", ErrInvalidConfig, err)
	}
	return &AttachmentStore{
		dir:      absDir,
		maxBytes: MaxAttachmentBytes,
	}, nil
}

// Dir returns the absolute root directory backing the store.
func (s *AttachmentStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// IsValidAttachmentID reports whether id is a 64-character lowercase hex SHA-256 digest.
func IsValidAttachmentID(id string) bool {
	if len(id) != attachmentIDHexLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// FormatAttachmentURI returns the canonical eri-attachment://<sha256_64hex> URI for id.
func FormatAttachmentURI(id string) (string, error) {
	if !IsValidAttachmentID(id) {
		return "", fmt.Errorf("%w: invalid attachment id %q", store.ErrInvalidInput, id)
	}
	return AttachmentURIPrefix + id, nil
}

// ParseAttachmentURI extracts and validates the 64-character lowercase hex ID from an eri-attachment:// URI.
func ParseAttachmentURI(uri string) (string, error) {
	if !strings.HasPrefix(uri, AttachmentURIPrefix) {
		return "", fmt.Errorf("%w: invalid attachment uri %q", store.ErrInvalidInput, uri)
	}
	id := strings.TrimPrefix(uri, AttachmentURIPrefix)
	if !IsValidAttachmentID(id) {
		return "", fmt.Errorf("%w: invalid attachment uri %q", store.ErrInvalidInput, uri)
	}
	return id, nil
}

func isAttachmentURI(uri string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(uri)), AttachmentURIScheme+":")
}

// Save validates, hashes, deduplicates, and atomically persists a raster image stream.
func (s *AttachmentStore) Save(ctx context.Context, r io.Reader, declaredMIME string) (AttachmentMeta, error) {
	if s == nil || s.dir == "" {
		return AttachmentMeta{}, fmt.Errorf("%w: attachment store is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return AttachmentMeta{}, err
	}
	if r == nil {
		return AttachmentMeta{}, fmt.Errorf("%w: attachment reader is nil", store.ErrInvalidInput)
	}

	canonicalDeclared, err := parseDeclaredImageMIME(declaredMIME)
	if err != nil {
		return AttachmentMeta{}, err
	}

	header, eof, err := readHeaderChunk(r)
	if err != nil {
		return AttachmentMeta{}, err
	}
	if len(header) == 0 {
		return AttachmentMeta{}, fmt.Errorf("%w: empty media payload", ErrUnsupportedMediaFormat)
	}

	format, ok := sniffAttachmentFormat(header)
	if !ok {
		return AttachmentMeta{}, fmt.Errorf("%w: unrecognized or disallowed image header", ErrUnsupportedMediaFormat)
	}
	if canonicalDeclared != "" && canonicalDeclared != format.mime {
		return AttachmentMeta{}, fmt.Errorf("%w: declared %q does not match detected %q", ErrUnsupportedMediaFormat, canonicalDeclared, format.mime)
	}

	if err := os.MkdirAll(s.dir, attachmentDirPerm); err != nil {
		return AttachmentMeta{}, fmt.Errorf("create attachment directory %s: %w", s.dir, err)
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return AttachmentMeta{}, fmt.Errorf("open attachment root %s: %w", s.dir, err)
	}
	defer func() { _ = root.Close() }()

	tmpName, tmp, err := createTempAttachmentFile(root)
	if err != nil {
		return AttachmentMeta{}, err
	}
	tmpClosed := false
	renamed := false
	defer func() {
		if !tmpClosed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = root.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(attachmentFilePerm); err != nil {
		return AttachmentMeta{}, fmt.Errorf("chmod temp attachment: %w", err)
	}

	hasher := sha256.New()
	var src io.Reader = bytes.NewReader(header)
	if !eof {
		src = io.MultiReader(src, r)
	}
	written, err := copyAttachmentBounded(ctx, tmp, hasher, src, s.maxBytes)
	if err != nil {
		return AttachmentMeta{}, err
	}
	if err := tmp.Sync(); err != nil {
		return AttachmentMeta{}, fmt.Errorf("sync temp attachment: %w", err)
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return AttachmentMeta{}, fmt.Errorf("close temp attachment: %w", err)
	}
	tmpClosed = true

	id := hex.EncodeToString(hasher.Sum(nil))
	finalName := id + format.ext
	meta := AttachmentMeta{
		ID:        id,
		URL:       AttachmentURIPrefix + id,
		MIME:      format.mime,
		SizeBytes: written,
	}

	if info, err := root.Lstat(finalName); err == nil {
		if !info.Mode().IsRegular() {
			return AttachmentMeta{}, fmt.Errorf("unsafe attachment entry %s: not a regular file", finalName)
		}
		if info.Size() == written {
			return meta, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return AttachmentMeta{}, fmt.Errorf("stat attachment %s: %w", finalName, err)
	}

	if err := os.Rename(filepath.Join(s.dir, tmpName), filepath.Join(s.dir, finalName)); err != nil {
		if info, statErr := root.Lstat(finalName); statErr == nil && info.Mode().IsRegular() {
			return meta, nil
		}
		return AttachmentMeta{}, fmt.Errorf("commit attachment %s: %w", finalName, err)
	}
	renamed = true
	return meta, nil
}

func (s *AttachmentStore) openRootForID(ctx context.Context, id string) (*os.Root, error) {
	if s == nil || s.dir == "" {
		return nil, fmt.Errorf("%w: attachment store is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsValidAttachmentID(id) {
		return nil, fmt.Errorf("%w: invalid attachment id %q", store.ErrInvalidInput, id)
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: attachment %s", store.ErrNotFound, id)
		}
		return nil, fmt.Errorf("open attachment root: %w", err)
	}
	return root, nil
}

// Stat returns metadata for a persisted attachment without loading its bytes into memory.
func (s *AttachmentStore) Stat(ctx context.Context, id string) (AttachmentMeta, error) {
	root, err := s.openRootForID(ctx, id)
	if err != nil {
		return AttachmentMeta{}, err
	}
	defer func() { _ = root.Close() }()

	_, meta, err := s.lookupInRoot(root, id)
	return meta, err
}

// Open opens a persisted attachment for streaming reads within the confined root directory.
func (s *AttachmentStore) Open(ctx context.Context, id string) (io.ReadCloser, AttachmentMeta, error) {
	root, err := s.openRootForID(ctx, id)
	if err != nil {
		return nil, AttachmentMeta{}, err
	}
	defer func() { _ = root.Close() }()

	name, meta, err := s.lookupInRoot(root, id)
	if err != nil {
		return nil, AttachmentMeta{}, err
	}
	f, err := root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, AttachmentMeta{}, fmt.Errorf("%w: attachment %s", store.ErrNotFound, id)
		}
		return nil, AttachmentMeta{}, fmt.Errorf("open attachment %s: %w", name, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, AttachmentMeta{}, fmt.Errorf("stat open attachment %s: %w", name, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, AttachmentMeta{}, fmt.Errorf("unsafe attachment entry %s: not a regular file", name)
	}
	if fi.Size() > s.maxBytes {
		_ = f.Close()
		return nil, AttachmentMeta{}, fmt.Errorf("%w: attachment %s exceeds %d bytes", ErrAttachmentTooLarge, id, s.maxBytes)
	}
	meta.SizeBytes = fi.Size()
	return f, meta, nil
}

// Read loads a persisted attachment's bytes and canonical metadata within the hard size limit.
func (s *AttachmentStore) Read(ctx context.Context, id string) ([]byte, AttachmentMeta, error) {
	rc, meta, err := s.Open(ctx, id)
	if err != nil {
		return nil, AttachmentMeta{}, err
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, s.maxBytes+1))
	if err != nil {
		return nil, AttachmentMeta{}, fmt.Errorf("read attachment %s: %w", id, err)
	}
	if int64(len(data)) > s.maxBytes {
		return nil, AttachmentMeta{}, fmt.Errorf("%w: attachment %s exceeds %d bytes", ErrAttachmentTooLarge, id, s.maxBytes)
	}
	meta.SizeBytes = int64(len(data))
	return data, meta, nil
}

func (s *AttachmentStore) lookupInRoot(root *os.Root, id string) (string, AttachmentMeta, error) {
	for _, f := range allowedAttachmentFormats {
		name := id + f.ext
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", AttachmentMeta{}, fmt.Errorf("stat attachment %s: %w", name, err)
		}
		// Reject symlinks and special files explicitly in addition to os.Root boundary checks.
		if !info.Mode().IsRegular() {
			return "", AttachmentMeta{}, fmt.Errorf("unsafe attachment entry %s: not a regular file", name)
		}
		if info.Size() > s.maxBytes {
			return "", AttachmentMeta{}, fmt.Errorf("%w: attachment %s exceeds %d bytes", ErrAttachmentTooLarge, id, s.maxBytes)
		}
		return name, AttachmentMeta{
			ID:        id,
			URL:       AttachmentURIPrefix + id,
			MIME:      f.mime,
			SizeBytes: info.Size(),
		}, nil
	}
	return "", AttachmentMeta{}, fmt.Errorf("%w: attachment %s", store.ErrNotFound, id)
}

func parseDeclaredImageMIME(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid media type %q", ErrUnsupportedMediaFormat, raw)
	}
	for _, f := range allowedAttachmentFormats {
		if mediaType == f.mime {
			return mediaType, nil
		}
	}
	return "", fmt.Errorf("%w: media type %q is not allowed", ErrUnsupportedMediaFormat, mediaType)
}

func readHeaderChunk(r io.Reader) ([]byte, bool, error) {
	var buf [attachmentSniffBytes]byte
	n, err := io.ReadFull(r, buf[:])
	switch {
	case err == nil:
		return buf[:n], false, nil
	case errors.Is(err, io.EOF):
		return nil, true, nil
	case errors.Is(err, io.ErrUnexpectedEOF):
		return buf[:n], true, nil
	default:
		return nil, false, fmt.Errorf("read attachment header: %w", err)
	}
}

func sniffAttachmentFormat(header []byte) (attachmentFormat, bool) {
	switch {
	case len(header) >= 8 && bytes.Equal(header[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return allowedAttachmentFormats[0], true
	case len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff:
		return allowedAttachmentFormats[1], true
	case len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")):
		return allowedAttachmentFormats[2], true
	case len(header) >= 6 && (bytes.Equal(header[:6], []byte("GIF87a")) || bytes.Equal(header[:6], []byte("GIF89a"))):
		return allowedAttachmentFormats[3], true
	default:
		return attachmentFormat{}, false
	}
}

func createTempAttachmentFile(root *os.Root) (string, *os.File, error) {
	var suffix [12]byte
	for range 8 {
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", nil, fmt.Errorf("generate temp attachment suffix: %w", err)
		}
		name := ".attachment-" + hex.EncodeToString(suffix[:]) + ".tmp"
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, attachmentFilePerm)
		if err == nil {
			return name, f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, fmt.Errorf("create temp attachment: %w", err)
		}
	}
	return "", nil, errors.New("create temp attachment: exhausted unique names")
}

func copyAttachmentBounded(ctx context.Context, dst io.Writer, hasher io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	var buf [attachmentCopyBuf]byte
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, readErr := src.Read(buf[:])
		if n > 0 {
			if written+int64(n) > maxBytes {
				return 0, fmt.Errorf("%w: exceeds %d bytes", ErrAttachmentTooLarge, maxBytes)
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return 0, fmt.Errorf("write temp attachment: %w", err)
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
		}
		if readErr == io.EOF {
			return written, nil
		}
		if readErr != nil {
			return 0, fmt.Errorf("read attachment stream: %w", readErr)
		}
	}
}

func hasMediaBlocks(blocks []model.ContentBlock) bool {
	for i := range blocks {
		if blocks[i].Type == model.BlockTypeMedia {
			return true
		}
	}
	return false
}

func validateMediaBlocks(blocks []model.ContentBlock) error {
	mediaCount := 0
	for i := range blocks {
		if blocks[i].Type != model.BlockTypeMedia {
			continue
		}
		mediaCount++
		if mediaCount > MaxMessageMediaBlocks {
			return fmt.Errorf("%w: at most %d media blocks are allowed per message", store.ErrInvalidInput, MaxMessageMediaBlocks)
		}
		m := blocks[i].Media
		if m == nil {
			return fmt.Errorf("%w: media block requires media payload", store.ErrInvalidInput)
		}
		if strings.TrimSpace(m.URL) == "" && len(m.Data) == 0 {
			return fmt.Errorf("%w: media block requires url or data", store.ErrInvalidInput)
		}
		if isAttachmentURI(m.URL) {
			if _, err := ParseAttachmentURI(m.URL); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runtime) validateUserMediaInput(ctx context.Context, sessionID string, blocks []model.ContentBlock) error {
	if !hasMediaBlocks(blocks) {
		return nil
	}
	sess, err := r.store.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if spec, ok := r.resolveSessionModelSpec(sess); ok && !spec.SupportsImageInput() {
		return fmt.Errorf("%w: model %s/%s does not accept image input", ErrImageInputUnsupported, spec.Provider, spec.Model)
	}
	for i := range blocks {
		if blocks[i].Type != model.BlockTypeMedia || blocks[i].Media == nil || !isAttachmentURI(blocks[i].Media.URL) {
			continue
		}
		id, err := ParseAttachmentURI(blocks[i].Media.URL)
		if err != nil {
			return err
		}
		if r.attachments == nil {
			return fmt.Errorf("%w: attachment %s", store.ErrNotFound, id)
		}
		if _, err := r.attachments.Stat(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) resolveSessionModelSpec(sess store.Session) (model.ModelSpec, bool) {
	if r == nil || r.router == nil {
		return model.ModelSpec{}, false
	}
	ref := strings.TrimSpace(sess.ActiveModel)
	if ref == "" {
		ref = r.router.defaultModel
	}
	if ref == "" {
		spec, err := r.router.resolveDefaultRegistrySpec()
		if err != nil {
			return model.ModelSpec{}, false
		}
		return spec, true
	}
	spec, matched, err := r.router.lookupCatalogSpec(ref)
	if err != nil || !matched {
		return model.ModelSpec{}, false
	}
	return spec, true
}
