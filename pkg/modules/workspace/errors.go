package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// MigrationNamespace is the schema_migrations namespace owned by pkg/modules/workspace.
	MigrationNamespace = "workspace"
	// CapabilityModule is the runtime capability identifier declared by pkg/modules/workspace.
	CapabilityModule = "pkg/modules/workspace"
	// TargetPrefix is the canonical ResolvedTarget prefix for workspace-scoped file targets,
	// aligned with pkg/tools ("workspace:<rel-path>").
	TargetPrefix = "workspace:"

	versionPrefix = "sha256:"
)

var (
	// ErrInvalidConfig indicates an invalid Manager or ModuleOption configuration.
	ErrInvalidConfig = errors.New("workspace: invalid configuration")
	// ErrInvalidInput indicates a missing, malformed, or out-of-range request argument.
	ErrInvalidInput = errors.New("workspace: invalid input")
	// ErrBindingNotFound indicates no local directory binding exists for the requested scope.
	ErrBindingNotFound = fmt.Errorf("%w: workspace binding not found", store.ErrNotFound)
	// ErrWorkspaceUnbound indicates neither the session nor its project has a bound local directory.
	ErrWorkspaceUnbound = errors.New("workspace: no local directory bound")
	// ErrWorkspaceUntrusted indicates the bound directory has not been trusted or its trust was revoked.
	// Since #148 file operations never return it (trust only gates loading of directory rules and Skills);
	// it is retained for API error-mapping compatibility.
	ErrWorkspaceUntrusted = errors.New("workspace: directory is not trusted")
	// ErrWorkspaceMissing indicates the bound directory does not exist or is not accessible on disk.
	ErrWorkspaceMissing = errors.New("workspace: bound directory is missing or inaccessible")
	// ErrDedicatedWorkspaceMissing indicates a session's dedicated directory or worktree is missing
	// or inaccessible on disk; callers must never fall back to the project default directory or CWD (#5 §3.2 #3).
	ErrDedicatedWorkspaceMissing = fmt.Errorf("%w: dedicated session workspace is missing", ErrWorkspaceMissing)
	// ErrPathEscape indicates a workspace-confined path (ReadFile/WriteFile/EditFile/ListDir, used by the
	// read-only Files API) attempts to escape the workspace root via traversal, absolute path, or symbolic
	// link. Tool path operations (ReadPath/WritePath/EditPath) are unfenced and never return it (#148).
	ErrPathEscape = errors.New("workspace: path escapes workspace root")
	// ErrVersionConflict indicates an optimistic concurrency check (ExpectedVersion or CreateOnly)
	// failed because the file on disk changed or already exists (#5 §3.2 #8).
	ErrVersionConflict = errors.New("workspace: file version conflict")
	// ErrFileNotFound indicates the requested file or directory does not exist inside the workspace.
	ErrFileNotFound = errors.New("workspace: file not found")
	// ErrIsDirectory indicates a file operation targeted a directory.
	ErrIsDirectory = errors.New("workspace: target is a directory")
	// ErrNotDirectory indicates a directory operation or parent traversal encountered a non-directory.
	ErrNotDirectory = errors.New("workspace: target is not a directory")
	// ErrBinaryFile indicates a text-only operation (such as EditFile) targeted a binary file.
	ErrBinaryFile = errors.New("workspace: target appears to be a binary file")
	// ErrFileTooLarge indicates a file exceeds the configured read or write byte limit.
	ErrFileTooLarge = fmt.Errorf("%w: file exceeds size limit", ErrInvalidInput)
	// ErrEditTargetNotFound indicates EditFile could not locate OldText in the target file.
	ErrEditTargetNotFound = errors.New("workspace: edit target text not found")
	// ErrEditTargetAmbiguous indicates EditFile matched OldText more than once without ReplaceAll.
	ErrEditTargetAmbiguous = errors.New("workspace: edit target text matched multiple locations")
)

// VersionConflictError wraps ErrVersionConflict with optional expected and current version fingerprints
// and whether the target file is currently missing on disk (#5 §3.2 #8).
type VersionConflictError struct {
	Path            string
	ExpectedVersion string
	CurrentVersion  string
	Missing         bool
}

// Error implements the error interface.
func (e *VersionConflictError) Error() string {
	switch {
	case e.Missing && e.ExpectedVersion != "":
		return fmt.Sprintf("%s: file %q does not exist (expected %s)", ErrVersionConflict, e.Path, e.ExpectedVersion)
	case e.ExpectedVersion != "" && e.CurrentVersion != "":
		return fmt.Sprintf("%s: file %q version mismatch (expected %s, current %s)", ErrVersionConflict, e.Path, e.ExpectedVersion, e.CurrentVersion)
	case e.Path != "":
		return fmt.Sprintf("%s: file %q", ErrVersionConflict, e.Path)
	default:
		return ErrVersionConflict.Error()
	}
}

// Unwrap allows errors.Is(err, ErrVersionConflict) to match VersionConflictError.
func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

// FormatResolvedTarget formats a normalized workspace-relative path as a canonical ResolvedTarget.
func FormatResolvedTarget(relPath string) string {
	return TargetPrefix + relPath
}

// ContentVersion returns the stable SHA-256 version fingerprint for file content bytes.
func ContentVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return versionPrefix + hex.EncodeToString(sum[:])
}
