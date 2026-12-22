package tools

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ResourceKind identifies the storage/transport class resolved from a tool target string.
type ResourceKind string

const (
	// ResourceKindWorkspaceFile identifies a local file path (#148, aligned with pi): relative to the
	// session working directory (may contain ".."), absolute, or "~"-prefixed.
	ResourceKindWorkspaceFile ResourceKind = "workspace_file"
	// ResourceKindBlob identifies an externalized oversized action output under <HomeDir>/blobs/.
	ResourceKindBlob ResourceKind = "blob"
	// ResourceKindWebURL identifies an HTTP or HTTPS URL.
	ResourceKindWebURL ResourceKind = "web_url"
	// ResourceKindMemory identifies a hierarchical Markdown memory asset (memory://...).
	ResourceKindMemory ResourceKind = "memory"
)

// Canonical prefixes used in core.CallMetadata.ResolvedTarget so PolicyHooks
// (such as pkg/modules/workspace) can match resource scopes without importing pkg/tools.
const (
	TargetPrefixWorkspace = "workspace:"
	TargetPrefixFile      = "file:"
	TargetPrefixBlob      = "blob:"
	TargetPrefixWeb       = "web:"
	TargetPrefixMemory    = "memory:"
)

// IsValid reports whether k is a supported ResourceKind.
func (k ResourceKind) IsValid() bool {
	switch k {
	case ResourceKindWorkspaceFile, ResourceKindBlob, ResourceKindWebURL, ResourceKindMemory:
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
	// ErrSecretDetected indicates a write or edit payload matched secret-detection rules and was blocked.
	ErrSecretDetected = errors.New("secret detected in content")
)

// VersionConflictError wraps ErrVersionConflict with optional expected and current version fingerprints
// and whether the target file is currently missing on disk.
type VersionConflictError struct {
	Path            string
	ExpectedVersion string
	CurrentVersion  string
	Missing         bool
}

// Error implements the error interface.
func (e *VersionConflictError) Error() string {
	if e == nil {
		return ErrVersionConflict.Error()
	}
	switch {
	case e.Missing && e.ExpectedVersion != "":
		return fmt.Sprintf("%s: %s no longer exists (expected %q)", ErrVersionConflict, e.Path, e.ExpectedVersion)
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
	if e == nil {
		return ErrEditAmbiguousMatch.Error()
	}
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

// SecretDetectedError wraps ErrSecretDetected with the matched rule name (never plaintext secret values).
type SecretDetectedError struct {
	Path string
	Rule string
}

// Error implements the error interface without exposing any secret material.
func (e *SecretDetectedError) Error() string {
	if e == nil {
		return ErrSecretDetected.Error()
	}
	switch {
	case e.Path != "" && e.Rule != "":
		return fmt.Sprintf("%s: %s (rule %s)", ErrSecretDetected, e.Path, e.Rule)
	case e.Rule != "":
		return fmt.Sprintf("%s (rule %s)", ErrSecretDetected, e.Rule)
	case e.Path != "":
		return fmt.Sprintf("%s: %s", ErrSecretDetected, e.Path)
	default:
		return ErrSecretDetected.Error()
	}
}

// Unwrap allows errors.Is(err, ErrSecretDetected) to match SecretDetectedError.
func (e *SecretDetectedError) Unwrap() error { return ErrSecretDetected }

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
//   - http:// / https:// (or canonical web:http(s)://...) -> web_url (ResolvedTarget: web:<url>)
//   - blob://<action_id> (or canonical blob:<action_id>) -> blob (ResolvedTarget: blob:<action_id>)
//   - memory://<rel-path> (or canonical memory:<rel-path>) -> memory (ResolvedTarget: memory:<rel-path>)
//   - absolute local paths (/abs, C:\abs), file:///abs, or canonical file:<abs> -> workspace_file
//     (ResolvedTarget: file:<abs-path>)
//   - ~ or ~/... (or canonical file:~/...) -> workspace_file (ResolvedTarget: file:~/<rel>)
//   - file://<rel-path>, canonical workspace:<rel-path>, or plain relative path (".." allowed) ->
//     workspace_file resolved against the session working directory (ResolvedTarget: workspace:<rel-path>)
//
// File paths are intentionally unfenced (#148, aligned with pi). Empty strings, invalid UTF-8,
// control characters, unknown URI schemes (including skill://; skills use real local paths),
// single-colon URIs other than the canonical prefixes (such as data:..., mailto:...) per
// RFC 3986 §4.2, drive-relative paths (c:foo), nested canonical prefixes, and escapes in
// memory/blob locators are rejected with ErrInvalidResourceTarget.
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
		case "file":
			return parseFileURITarget(raw, rest)
		default:
			return ResourceTarget{}, fmt.Errorf("%w: unsupported URI scheme %q", ErrInvalidResourceTarget, scheme)
		}
	}

	if isDriveAbsolute(trimmed) {
		return parseLocalPathTarget(raw, trimmed)
	}

	// RFC 3986 §4.2: a relative-path reference cannot contain a colon in its first path segment.
	// Accept the canonical ResolvedTarget prefixes idempotently (so echoed tool output headers
	// round-trip safely and stay properly classified) and reject all other single-colon URIs.
	if prefix, rest, hasColon := splitFirstSegmentColon(trimmed); hasColon {
		switch strings.ToLower(prefix) {
		case "workspace":
			return parseCanonicalWorkspaceTarget(raw, rest)
		case "file":
			return parseCanonicalFileTarget(raw, rest)
		case "blob":
			return parseBlobTarget(raw, rest)
		case "web":
			return parseCanonicalWebTarget(raw, rest)
		case "memory":
			return parseRelativeSchemeTarget(raw, ResourceKindMemory, TargetPrefixMemory, rest)
		default:
			return ResourceTarget{}, fmt.Errorf("%w: unsupported colon-prefixed target %q", ErrInvalidResourceTarget, raw)
		}
	}

	return parseLocalPathTarget(raw, trimmed)
}

// parseFileURITarget handles file://<rest>: an absolute rest (file:///abs) is a local absolute path,
// otherwise rest is a working-directory-relative path (backward compatible).
func parseFileURITarget(raw, rest string) (ResourceTarget, error) {
	trimmed := strings.TrimSpace(rest)
	if strings.HasPrefix(trimmed, "/") {
		if isDriveAbsolute(trimmed[1:]) {
			trimmed = trimmed[1:]
		}
		return parseAbsoluteLocalTarget(raw, trimmed)
	}
	return parseCanonicalWorkspaceTarget(raw, rest)
}

// parseCanonicalFileTarget accepts the canonical file:<abs> and file:~/... ResolvedTarget forms.
func parseCanonicalFileTarget(raw, rest string) (ResourceTarget, error) {
	trimmed := strings.TrimSpace(rest)
	switch {
	case isHomeRelativePath(trimmed):
		return parseHomeLocalTarget(raw, trimmed)
	case strings.HasPrefix(trimmed, "/") || isDriveAbsolute(trimmed):
		return parseAbsoluteLocalTarget(raw, trimmed)
	default:
		return ResourceTarget{}, fmt.Errorf("%w: file target %q must be an absolute or ~ path", ErrInvalidResourceTarget, raw)
	}
}

// parseLocalPathTarget classifies a plain local path as home-relative, absolute, or relative to the
// session working directory.
func parseLocalPathTarget(raw, trimmed string) (ResourceTarget, error) {
	switch {
	case isHomeRelativePath(trimmed):
		return parseHomeLocalTarget(raw, trimmed)
	case strings.HasPrefix(trimmed, "/") || isDriveAbsolute(trimmed):
		return parseAbsoluteLocalTarget(raw, trimmed)
	default:
		return parseWorkspaceTarget(raw, trimmed)
	}
}

func parseAbsoluteLocalTarget(raw, abs string) (ResourceTarget, error) {
	slashed := strings.ReplaceAll(abs, `\`, "/")
	var locator string
	if isDriveAbsolute(slashed) {
		locator = slashed[:2] + path.Clean(slashed[2:])
	} else {
		locator = path.Clean(slashed)
	}
	return ResourceTarget{
		Kind:           ResourceKindWorkspaceFile,
		Raw:            raw,
		Locator:        locator,
		ResolvedTarget: TargetPrefixFile + locator,
	}, nil
}

func parseHomeLocalTarget(raw, homePath string) (ResourceTarget, error) {
	rest := strings.ReplaceAll(homePath[1:], `\`, "/")
	trimmedRest := strings.TrimLeft(rest, "/")
	locator := "~"
	if trimmedRest != "" {
		cleaned := path.Clean(trimmedRest)
		if cleaned != "." && cleaned != "" {
			locator = "~/" + cleaned
		}
	}
	return ResourceTarget{
		Kind:           ResourceKindWorkspaceFile,
		Raw:            raw,
		Locator:        locator,
		ResolvedTarget: TargetPrefixFile + locator,
	}, nil
}

func isHomeRelativePath(s string) bool {
	return s == "~" || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`)
}

// isDriveAbsolute reports whether s is a Windows drive-qualified absolute path such as C:\x or C:/x.
func isDriveAbsolute(s string) bool {
	return len(s) >= 3 && hasDrivePrefix(s) && (s[2] == '/' || s[2] == '\\')
}

func splitFirstSegmentColon(s string) (prefix, rest string, ok bool) {
	segEnd := strings.IndexAny(s, `/\`)
	colonIdx := strings.IndexByte(s, ':')
	if colonIdx < 0 {
		return "", "", false
	}
	if segEnd >= 0 && colonIdx > segEnd {
		return "", "", false
	}
	return s[:colonIdx], s[colonIdx+1:], true
}

func parseCanonicalWebTarget(raw, rest string) (ResourceTarget, error) {
	trimmed := strings.TrimSpace(rest)
	scheme, _, hasScheme := splitURIScheme(trimmed)
	if !hasScheme || (scheme != "http" && scheme != "https") {
		return ResourceTarget{}, fmt.Errorf("%w: web target must contain an http(s):// URL", ErrInvalidResourceTarget)
	}
	return parseWebTarget(raw, trimmed)
}

func isCanonicalTargetPrefix(prefix string) bool {
	switch strings.ToLower(prefix) {
	case "workspace", "file", "blob", "web", "memory":
		return true
	default:
		return false
	}
}

func parseCanonicalWorkspaceTarget(raw, rest string) (ResourceTarget, error) {
	trimmed := strings.TrimSpace(rest)
	if _, _, hasScheme := splitURIScheme(trimmed); hasScheme {
		return ResourceTarget{}, fmt.Errorf("%w: workspace path must not contain a URI scheme", ErrInvalidResourceTarget)
	}
	if prefix, _, hasColon := splitFirstSegmentColon(trimmed); hasColon && isCanonicalTargetPrefix(prefix) {
		return ResourceTarget{}, fmt.Errorf("%w: workspace path must not contain a canonical target prefix %q", ErrInvalidResourceTarget, prefix)
	}
	return parseWorkspaceTarget(raw, rest)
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
	if strings.ContainsAny(actionID, `/\:?#`) {
		return fmt.Errorf("%w: invalid blob action_id %q", ErrInvalidResourceTarget, actionID)
	}
	return nil
}

func parseRelativeSchemeTarget(raw string, kind ResourceKind, prefix, rel string) (ResourceTarget, error) {
	trimmed := strings.TrimSpace(rel)
	if _, _, hasScheme := splitURIScheme(trimmed); hasScheme {
		return ResourceTarget{}, fmt.Errorf("%w: %s path must not contain a URI scheme", ErrInvalidResourceTarget, kind)
	}
	if _, _, hasColon := splitFirstSegmentColon(trimmed); hasColon {
		return ResourceTarget{}, fmt.Errorf("%w: %s path must not contain a colon prefix in its first segment", ErrInvalidResourceTarget, kind)
	}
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

func formatRetryTarget(target ResourceTarget) string {
	if target.Kind == ResourceKindMemory {
		return "memory://" + target.Locator
	}
	if strings.TrimSpace(target.Locator) != target.Locator {
		return "./" + target.Locator
	}
	if _, _, hasColon := splitFirstSegmentColon(target.Locator); hasColon {
		return "./" + target.Locator
	}
	return target.Locator
}

func parseWorkspaceTarget(raw, rel string) (ResourceTarget, error) {
	clean, err := normalizeWorkingDirRelative(rel)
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

// normalizeWorkingDirRelative cleans a path relative to the session working directory. Unlike
// memory locators, ".." segments are allowed (#148); absolute and drive-qualified forms are
// handled by the caller and rejected here.
func normalizeWorkingDirRelative(rawRel string) (string, error) {
	const scope = "workspace"
	trimmed := strings.TrimSpace(rawRel)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s path must not be empty", ErrInvalidResourceTarget, scope)
	}
	if hasDrivePrefix(trimmed) {
		return "", fmt.Errorf("%w: %s path %q is drive-relative; use an absolute path such as C:\\dir\\file", ErrInvalidResourceTarget, scope, rawRel)
	}
	slashed := strings.ReplaceAll(trimmed, `\`, "/")
	if strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("%w: %s path %q must be relative", ErrInvalidResourceTarget, scope, rawRel)
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." {
		return "", fmt.Errorf("%w: %s path %q refers to the working directory itself", ErrInvalidResourceTarget, scope, rawRel)
	}
	if hasDrivePrefix(cleaned) {
		return "", fmt.Errorf("%w: %s path %q is drive-relative; use an absolute path such as C:\\dir\\file", ErrInvalidResourceTarget, scope, rawRel)
	}
	if _, _, hasScheme := splitURIScheme(cleaned); hasScheme {
		return "", fmt.Errorf("%w: %s path %q must not contain a URI scheme", ErrInvalidResourceTarget, scope, rawRel)
	}
	if prefix, _, hasColon := splitFirstSegmentColon(cleaned); hasColon && isCanonicalTargetPrefix(prefix) {
		return "", fmt.Errorf("%w: %s path %q must not contain a canonical target prefix %q", ErrInvalidResourceTarget, scope, rawRel, prefix)
	}
	return cleaned, nil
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
	// Reject traversal/empty/dot segments before path.Clean so callers cannot silently rewrite scopes or hide segments.
	for _, seg := range strings.Split(slashed, "/") {
		if seg == "" {
			return "", fmt.Errorf("%w: %s path %q must not contain empty path segments", ErrInvalidResourceTarget, scope, rawRel)
		}
		if seg == ".." || seg == "." {
			return "", fmt.Errorf("%w: %s path %q must not contain %q segments", ErrInvalidResourceTarget, scope, rawRel, seg)
		}
	}
	if strings.ContainsAny(slashed, ":?#") {
		return "", fmt.Errorf("%w: %s path %q must not contain ':', '?', or '#'", ErrInvalidResourceTarget, scope, rawRel)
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
	Path             string
	Content          string
	Version          string
	StartLine        int
	EndLine          int
	TotalLines       int
	TotalBytes       int64
	Truncated        bool
	NextOffset       int
	WrappedLongLines bool
	IsBinary         bool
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
	SessionID string
	ActionID  string
	Offset    int // 1-based starting line/chunk; 0 defaults to 1, negative values are invalid.
	Limit     int // Maximum lines/chunks to return; 0 uses reader default, negative values are invalid.
}

// ReadBlobResult returns a bounded slice of an action output blob.
type ReadBlobResult struct {
	ActionID         string
	Content          string
	StartLine        int
	EndLine          int
	TotalLines       int
	TotalBytes       int64
	Truncated        bool
	NextOffset       int
	WrappedLongLines bool // True when any physical line exceeded the per-read byte budget and was wrapped into UTF-8-safe chunks.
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

// ReadKnowledgeRequest describes a bounded read of a memory:// resource.
// Path is the scheme-less logical memory locator (e.g. "global/MEMORY.md" or "project/decisions.md").
type ReadKnowledgeRequest struct {
	SessionID string
	Path      string
	Offset    int // 1-based starting line; <= 0 defaults to 1.
	Limit     int // Maximum lines to return; <= 0 uses backend default.
}

// ReadKnowledgeResult returns content and optional version metadata for a memory:// asset.
// When populated, Path MUST use the scheme-less logical locator format (never a host filesystem path).
type ReadKnowledgeResult struct {
	Path             string
	Content          string
	Version          string
	StartLine        int
	EndLine          int
	TotalLines       int
	TotalBytes       int64
	Truncated        bool
	NextOffset       int
	WrappedLongLines bool
}

// KnowledgeReader reads memory:// assets (wired in Slice 2E).
type KnowledgeReader interface {
	ReadKnowledge(ctx context.Context, req ReadKnowledgeRequest) (ReadKnowledgeResult, error)
}

// WriteKnowledgeRequest describes an atomic create or overwrite of a memory:// resource.
// Path is the scheme-less logical memory locator (e.g. "global/MEMORY.md" or "project/decisions.md").
type WriteKnowledgeRequest struct {
	SessionID       string
	Path            string
	Content         string
	ExpectedVersion string
	CreateOnly      bool
}

// WriteKnowledgeResult reports the outcome of an atomic memory:// resource write.
// When populated, Path MUST use the scheme-less logical locator format (never a host filesystem path).
type WriteKnowledgeResult struct {
	Path         string
	Version      string
	Created      bool
	BytesWritten int
	TotalLines   int
	EditDiffRef  string
	DiffSummary  string
}

// KnowledgeWriter atomically creates or overwrites memory:// assets with optimistic version and secret checks.
type KnowledgeWriter interface {
	WriteKnowledge(ctx context.Context, req WriteKnowledgeRequest) (WriteKnowledgeResult, error)
}

// EditKnowledgeRequest describes an exact text replacement on an existing memory:// resource.
// Path is the scheme-less logical memory locator (e.g. "global/MEMORY.md" or "project/decisions.md").
type EditKnowledgeRequest struct {
	SessionID       string
	Path            string
	OldText         string
	NewText         string
	ExpectedVersion string
	ReplaceAll      bool
}

// EditKnowledgeResult reports the outcome and diff metadata of an exact memory:// resource edit.
// When populated, Path MUST use the scheme-less logical locator format (never a host filesystem path).
type EditKnowledgeResult struct {
	Path         string
	Version      string
	Replacements int
	EditDiffRef  string
	Diff         string
	DiffSummary  string
}

// KnowledgeEditor performs exact optimistic-locked edits on memory:// assets.
type KnowledgeEditor interface {
	EditKnowledge(ctx context.Context, req EditKnowledgeRequest) (EditKnowledgeResult, error)
}
