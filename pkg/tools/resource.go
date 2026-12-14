package tools

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ResourceKind identifies the storage/transport class resolved from a tool target string.
type ResourceKind string

const (
	// ResourceKindWorkspaceFile identifies a file path relative to the active workspace root.
	ResourceKindWorkspaceFile ResourceKind = "workspace_file"
	// ResourceKindBlob identifies an externalized oversized action output under <HomeDir>/blobs/.
	ResourceKindBlob ResourceKind = "blob"
	// ResourceKindWebURL identifies an HTTP or HTTPS URL.
	ResourceKindWebURL ResourceKind = "web_url"
	// ResourceKindMemory identifies a hierarchical Markdown memory asset (memory://...).
	ResourceKindMemory ResourceKind = "memory"
	// ResourceKindSkill identifies a skill document or bundled resource (skill://...).
	ResourceKindSkill ResourceKind = "skill"
)

// Canonical prefixes used in core.CallMetadata.ResolvedTarget so PolicyHooks
// (such as pkg/modules/workspace) can match resource scopes without importing pkg/tools.
const (
	TargetPrefixWorkspace = "workspace:"
	TargetPrefixBlob      = "blob:"
	TargetPrefixWeb       = "web:"
	TargetPrefixMemory    = "memory:"
	TargetPrefixSkill     = "skill:"
)

// IsValid reports whether k is a supported ResourceKind.
func (k ResourceKind) IsValid() bool {
	switch k {
	case ResourceKindWorkspaceFile, ResourceKindBlob, ResourceKindWebURL, ResourceKindMemory, ResourceKindSkill:
		return true
	default:
		return false
	}
}

// Sentinel errors shared between standard tools and injected backend adapters.
var (
	// ErrInvalidResourceTarget indicates an empty, malformed, escaping, or unsupported target address.
	ErrInvalidResourceTarget = errors.New("invalid resource target")
	// ErrUnsupportedTargetKind indicates a tool was invoked with a valid target of an unsupported ResourceKind.
	ErrUnsupportedTargetKind = errors.New("unsupported resource target kind")
	// ErrCapabilityUnavailable indicates the backend reader/writer/editor required for a target is not wired.
	ErrCapabilityUnavailable = errors.New("tool capability unavailable")
	// ErrNotFound indicates the requested file, blob, or knowledge resource does not exist.
	ErrNotFound = errors.New("resource not found")
	// ErrAlreadyExists indicates a create-only write targeted an existing resource.
	ErrAlreadyExists = errors.New("resource already exists")
	// ErrVersionConflict indicates an optimistic-lock expected_version mismatch (Issue #5 §3.2 #8).
	ErrVersionConflict = errors.New("resource version conflict")
	// ErrEditMatchNotFound indicates edit's old_text did not occur in the target file.
	ErrEditMatchNotFound = errors.New("edit target text not found")
	// ErrEditAmbiguousMatch indicates edit's old_text matched multiple locations when replace_all is false.
	ErrEditAmbiguousMatch = errors.New("edit target text matched multiple locations")
	// ErrBinaryFile indicates a binary file cannot be edited as UTF-8 text.
	ErrBinaryFile = errors.New("binary file")
)

// VersionConflictError wraps ErrVersionConflict with optional expected and current version fingerprints.
type VersionConflictError struct {
	Path            string
	ExpectedVersion string
	CurrentVersion  string
}

// Error implements the error interface.
func (e *VersionConflictError) Error() string {
	switch {
	case e.ExpectedVersion != "" && e.CurrentVersion != "":
		return fmt.Sprintf("%s: %s (expected %q, current %q)", ErrVersionConflict, e.Path, e.ExpectedVersion, e.CurrentVersion)
	case e.Path != "":
		return fmt.Sprintf("%s: %s", ErrVersionConflict, e.Path)
	default:
		return ErrVersionConflict.Error()
	}
}

// Unwrap allows errors.Is(err, ErrVersionConflict) to match VersionConflictError.
func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

// AmbiguousMatchError wraps ErrEditAmbiguousMatch with the observed occurrence count.
type AmbiguousMatchError struct {
	Path       string
	MatchCount int
}

// Error implements the error interface.
func (e *AmbiguousMatchError) Error() string {
	if e.MatchCount > 0 {
		return fmt.Sprintf("%s: %s (%d matches)", ErrEditAmbiguousMatch, e.Path, e.MatchCount)
	}
	if e.Path != "" {
		return fmt.Sprintf("%s: %s", ErrEditAmbiguousMatch, e.Path)
	}
	return ErrEditAmbiguousMatch.Error()
}

// Unwrap allows errors.Is(err, ErrEditAmbiguousMatch) to match AmbiguousMatchError.
func (e *AmbiguousMatchError) Unwrap() error { return ErrEditAmbiguousMatch }

// ResourceTarget holds the normalized resource classification and canonical policy target.
type ResourceTarget struct {
	Kind           ResourceKind `json:"kind"`
	Raw            string       `json:"raw"`
	Locator        string       `json:"locator"`
	ResolvedTarget string       `json:"resolved_target"`
}

// ParseResourceTarget parses raw into a canonical ResourceTarget.
//
// Routing rules:
//   - http:// / https:// -> web_url (ResolvedTarget: web:<url>)
//   - blob://<action_id> -> blob (ResolvedTarget: blob:<action_id>)
//   - memory://<rel-path> -> memory (ResolvedTarget: memory:<rel-path>)
//   - skill://<rel-path> -> skill (ResolvedTarget: skill:<rel-path>)
//   - file://<rel-path> or plain workspace relative path -> workspace_file (ResolvedTarget: workspace:<rel-path>)
//
// Empty strings, invalid UTF-8, control characters, unknown URI schemes, absolute paths,
// drive-qualified paths, and parent-directory escapes are rejected with ErrInvalidResourceTarget.
func ParseResourceTarget(raw string) (ResourceTarget, error) {
	if !utf8.ValidString(raw) {
		return ResourceTarget{}, fmt.Errorf("%w: target must be valid UTF-8", ErrInvalidResourceTarget)
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return ResourceTarget{}, fmt.Errorf("%w: target must not contain control characters", ErrInvalidResourceTarget)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ResourceTarget{}, fmt.Errorf("%w: target must not be empty", ErrInvalidResourceTarget)
	}

	if scheme, rest, hasScheme := splitURIScheme(trimmed); hasScheme {
		switch scheme {
		case "http", "https":
			return parseWebTarget(raw, trimmed)
		case "blob":
			return parseBlobTarget(raw, rest)
		case "memory":
			return parseRelativeSchemeTarget(raw, ResourceKindMemory, TargetPrefixMemory, rest)
		case "skill":
			return parseRelativeSchemeTarget(raw, ResourceKindSkill, TargetPrefixSkill, rest)
		case "file":
			return parseWorkspaceTarget(raw, rest)
		default:
			return ResourceTarget{}, fmt.Errorf("%w: unsupported URI scheme %q", ErrInvalidResourceTarget, scheme)
		}
	}

	return parseWorkspaceTarget(raw, trimmed)
}

func splitURIScheme(s string) (scheme, rest string, ok bool) {
	idx := strings.Index(s, "://")
	if idx < 0 {
		return "", "", false
	}
	candidate := s[:idx]
	if candidate == "" {
		return "", s[idx+3:], true
	}
	if !isURIScheme(candidate) {
		return "", "", false
	}
	return strings.ToLower(candidate), s[idx+3:], true
}

func isURIScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		isDigit := b >= '0' && b <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if i > 0 && !isAlpha && !isDigit && b != '+' && b != '-' && b != '.' {
			return false
		}
	}
	return len(s) > 0
}

func parseWebTarget(raw, trimmed string) (ResourceTarget, error) {
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return ResourceTarget{}, fmt.Errorf("%w: web URL must not contain whitespace", ErrInvalidResourceTarget)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ResourceTarget{}, fmt.Errorf("%w: invalid web URL: %w", ErrInvalidResourceTarget, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Host == "" || u.Hostname() == "" {
		return ResourceTarget{}, fmt.Errorf("%w: web URL missing host", ErrInvalidResourceTarget)
	}
	locator := u.String()
	return ResourceTarget{
		Kind:           ResourceKindWebURL,
		Raw:            raw,
		Locator:        locator,
		ResolvedTarget: TargetPrefixWeb + locator,
	}, nil
}

func parseBlobTarget(raw, actionID string) (ResourceTarget, error) {
	if err := ValidateBlobActionID(actionID); err != nil {
		return ResourceTarget{}, err
	}
	return ResourceTarget{
		Kind:           ResourceKindBlob,
		Raw:            raw,
		Locator:        actionID,
		ResolvedTarget: TargetPrefixBlob + actionID,
	}, nil
}

// ValidateBlobActionID checks that actionID is safe to resolve to <blobsDir>/<actionID>.txt
// without path traversal, hidden temporary file access, or URI query/fragment ambiguity.
func ValidateBlobActionID(actionID string) error {
	if actionID == "" {
		return fmt.Errorf("%w: blob action_id must not be empty", ErrInvalidResourceTarget)
	}
	if !utf8.ValidString(actionID) {
		return fmt.Errorf("%w: blob action_id must be valid UTF-8", ErrInvalidResourceTarget)
	}
	for _, r := range actionID {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: blob action_id %q contains whitespace or control characters", ErrInvalidResourceTarget, actionID)
		}
	}
	if strings.HasPrefix(actionID, ".") {
		return fmt.Errorf("%w: blob action_id %q must not start with '.'", ErrInvalidResourceTarget, actionID)
	}
	if strings.ContainsAny(actionID, `/\:?#`) || filepath.IsAbs(actionID) || filepath.Base(actionID) != actionID {
		return fmt.Errorf("%w: invalid blob action_id %q", ErrInvalidResourceTarget, actionID)
	}
	return nil
}

func parseRelativeSchemeTarget(raw string, kind ResourceKind, prefix, rel string) (ResourceTarget, error) {
	clean, err := normalizeRelativeLocator(rel, string(kind))
	if err != nil {
		return ResourceTarget{}, err
	}
	return ResourceTarget{
		Kind:           kind,
		Raw:            raw,
		Locator:        clean,
		ResolvedTarget: prefix + clean,
	}, nil
}

func parseWorkspaceTarget(raw, rel string) (ResourceTarget, error) {
	clean, err := normalizeRelativeLocator(rel, "workspace")
	if err != nil {
		return ResourceTarget{}, err
	}
	return ResourceTarget{
		Kind:           ResourceKindWorkspaceFile,
		Raw:            raw,
		Locator:        clean,
		ResolvedTarget: TargetPrefixWorkspace + clean,
	}, nil
}

func normalizeRelativeLocator(rawRel, scope string) (string, error) {
	trimmed := strings.TrimSpace(rawRel)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s path must not be empty", ErrInvalidResourceTarget, scope)
	}
	if hasDrivePrefix(trimmed) {
		return "", fmt.Errorf("%w: %s path %q must be relative (drive prefix not allowed)", ErrInvalidResourceTarget, scope, rawRel)
	}
	slashed := strings.ReplaceAll(trimmed, `\`, "/")
	if strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("%w: %s path %q must be relative", ErrInvalidResourceTarget, scope, rawRel)
	}
	cleaned := path.Clean(slashed)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: %s path %q escapes root", ErrInvalidResourceTarget, scope, rawRel)
	}
	if hasDrivePrefix(cleaned) {
		return "", fmt.Errorf("%w: %s path %q must be relative", ErrInvalidResourceTarget, scope, rawRel)
	}
	return cleaned, nil
}

func hasDrivePrefix(s string) bool {
	if len(s) < 2 {
		return false
	}
	b := s[0]
	isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
	return isAlpha && s[1] == ':'
}

// ReadFileRequest describes a bounded read of a workspace file scoped to a session.
type ReadFileRequest struct {
	SessionID string
	Path      string
	Offset    int // 1-based starting line; <= 0 defaults to 1.
	Limit     int // Maximum lines to return; <= 0 uses backend default.
}

// ReadFileResult returns file text, line pagination bounds, and an optimistic-lock version fingerprint.
type ReadFileResult struct {
	Path       string
	Content    string
	Version    string
	StartLine  int
	EndLine    int
	TotalLines int
	TotalBytes int64
	Truncated  bool
	NextOffset int
	IsBinary   bool
}

// FileReader reads files from the active session's bound workspace.
type FileReader interface {
	ReadFile(ctx context.Context, req ReadFileRequest) (ReadFileResult, error)
}

// WriteFileRequest describes an atomic create or overwrite of a workspace file.
type WriteFileRequest struct {
	SessionID       string
	Path            string
	Content         string
	ExpectedVersion string
	CreateOnly      bool
}

// WriteFileResult reports the outcome of an atomic workspace file write.
type WriteFileResult struct {
	Path         string
	Version      string
	Created      bool
	BytesWritten int
	TotalLines   int
	EditDiffRef  string
	DiffSummary  string
}

// FileWriter atomically creates or overwrites workspace files with optimistic version protection.
type FileWriter interface {
	WriteFile(ctx context.Context, req WriteFileRequest) (WriteFileResult, error)
}

// EditFileRequest describes an exact text replacement on an existing workspace file.
type EditFileRequest struct {
	SessionID       string
	Path            string
	OldText         string
	NewText         string
	ExpectedVersion string
	ReplaceAll      bool
}

// EditFileResult reports the outcome and diff metadata of an exact workspace file edit.
type EditFileResult struct {
	Path         string
	Version      string
	Replacements int
	EditDiffRef  string
	Diff         string
	DiffSummary  string
}

// FileEditor performs exact optimistic-locked edits on workspace files.
type FileEditor interface {
	EditFile(ctx context.Context, req EditFileRequest) (EditFileResult, error)
}

// ReadBlobRequest describes a bounded read of an externalized action output blob.
type ReadBlobRequest struct {
	ActionID string
	Offset   int // 1-based starting line; <= 0 defaults to 1.
	Limit    int // Maximum lines to return; <= 0 uses reader default.
}

// ReadBlobResult returns a bounded slice of an action output blob.
type ReadBlobResult struct {
	ActionID   string
	Content    string
	StartLine  int
	EndLine    int
	TotalLines int
	TotalBytes int64
	Truncated  bool
	NextOffset int
}

// BlobReader reads oversized action output blobs stored under <HomeDir>/blobs/<action_id>.txt.
type BlobReader interface {
	ReadBlob(ctx context.Context, req ReadBlobRequest) (ReadBlobResult, error)
}

// ReadWebRequest describes a bounded read of an HTTP or HTTPS URL.
type ReadWebRequest struct {
	SessionID string
	URL       string
	Offset    int // 1-based starting line; <= 0 defaults to 1.
	Limit     int // Maximum lines to return; <= 0 uses backend default.
}

// ReadWebResult returns extracted web content and provenance metadata.
type ReadWebResult struct {
	URL         string
	FinalURL    string
	Title       string
	ContentType string
	Content     string
	StartLine   int
	EndLine     int
	TotalLines  int
	Truncated   bool
	NextOffset  int
}

// WebReader fetches and extracts content for web_url targets (wired in Slice 2F).
type WebReader interface {
	ReadWeb(ctx context.Context, req ReadWebRequest) (ReadWebResult, error)
}

// ReadKnowledgeRequest describes a bounded read of a memory:// or skill:// resource.
type ReadKnowledgeRequest struct {
	SessionID string
	Kind      ResourceKind
	Path      string
	Offset    int // 1-based starting line; <= 0 defaults to 1.
	Limit     int // Maximum lines to return; <= 0 uses backend default.
}

// ReadKnowledgeResult returns content and optional version metadata for memory or skill assets.
type ReadKnowledgeResult struct {
	Kind       ResourceKind
	Path       string
	Content    string
	Version    string
	StartLine  int
	EndLine    int
	TotalLines int
	Truncated  bool
	NextOffset int
}

// KnowledgeReader reads memory:// and skill:// assets (wired in Slice 2E).
type KnowledgeReader interface {
	ReadKnowledge(ctx context.Context, req ReadKnowledgeRequest) (ReadKnowledgeResult, error)
}
