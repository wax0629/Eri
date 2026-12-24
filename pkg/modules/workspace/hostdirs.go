package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const hostDirPerm os.FileMode = 0o755

const (
	// DefaultBrowseDirsLimit is the default maximum subdirectory count returned by BrowseHostDirs.
	DefaultBrowseDirsLimit = 200
	// MaxBrowseDirsLimit is the upper bound for BrowseHostDirsRequest.Limit.
	MaxBrowseDirsLimit = 500
	maxDirNameBytes    = 255
)

// BrowseHostDirsRequest configures a read-only listing of local host subdirectories.
type BrowseHostDirsRequest struct {
	Path       string
	ShowHidden bool
	Prefix     string
	Limit      int
}

// HostDirEntry describes one subdirectory entry returned by BrowseHostDirs.
type HostDirEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsGitRepo bool   `json:"is_git_repo"`
	IsSymlink bool   `json:"is_symlink"`
	Hidden    bool   `json:"hidden"`
}

// BrowseHostDirsResult holds resolved directory metadata and filtered subdirectory entries.
type BrowseHostDirsResult struct {
	Path       string         `json:"path"`
	ParentPath string         `json:"parent_path"`
	HomePath   string         `json:"home_path"`
	IsGitRepo  bool           `json:"is_git_repo"`
	Entries    []HostDirEntry `json:"entries"`
	Truncated  bool           `json:"truncated"`
}

// CreateHostDirRequest configures creating a single empty subdirectory beneath ParentPath.
type CreateHostDirRequest struct {
	ParentPath string
	Name       string
}

// CreateHostDirResult describes a newly created local subdirectory.
type CreateHostDirResult struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	ParentPath string `json:"parent_path"`
	IsGitRepo  bool   `json:"is_git_repo"`
}

type hostDirCandidate struct {
	name      string
	lowerName string
	path      string
	isSymlink bool
	hidden    bool
}

// BrowseHostDirs lists immediate subdirectories of a local host directory without reading files or spawning git.
func (m *Manager) BrowseHostDirs(ctx context.Context, req BrowseHostDirsRequest) (BrowseHostDirsResult, error) {
	if err := m.requireReady(); err != nil {
		return BrowseHostDirsResult{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return BrowseHostDirsResult{}, err
	}
	if !utf8.ValidString(req.Prefix) {
		return BrowseHostDirsResult{}, fmt.Errorf("%w: prefix must be valid UTF-8", ErrInvalidInput)
	}
	if strings.ContainsRune(req.Prefix, '\x00') {
		return BrowseHostDirsResult{}, fmt.Errorf("%w: prefix contains NUL byte", ErrInvalidInput)
	}
	limit := req.Limit
	if limit == 0 {
		limit = DefaultBrowseDirsLimit
	}
	if limit < 0 || limit > MaxBrowseDirsLimit {
		return BrowseHostDirsResult{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidInput, MaxBrowseDirsLimit)
	}

	homePath := m.optionalHomeDir()
	targetPath, err := m.resolveHostDirPath(req.Path, true, homePath)
	if err != nil {
		return BrowseHostDirsResult{}, err
	}

	info, err := os.Stat(targetPath)
	if err != nil {
		return BrowseHostDirsResult{}, classifyHostFSErr(err)
	}
	if !info.IsDir() {
		return BrowseHostDirsResult{}, fmt.Errorf("%w: target path is not a directory", ErrNotDirectory)
	}

	dirEntries, err := os.ReadDir(targetPath)
	if err != nil {
		return BrowseHostDirsResult{}, classifyHostFSErr(err)
	}

	prefixLower := strings.ToLower(req.Prefix)
	candidates := make([]hostDirCandidate, 0, len(dirEntries))
	for _, de := range dirEntries {
		if err := c.Err(); err != nil {
			return BrowseHostDirsResult{}, err
		}
		name := de.Name()
		hidden := strings.HasPrefix(name, ".")
		if !req.ShowHidden && hidden {
			continue
		}
		lowerName := strings.ToLower(name)
		if prefixLower != "" && !strings.HasPrefix(lowerName, prefixLower) {
			continue
		}

		entryPath := filepath.Join(targetPath, name)
		isSymlink := de.Type()&os.ModeSymlink != 0
		if isSymlink {
			targetInfo, statErr := os.Stat(entryPath)
			if statErr != nil || !targetInfo.IsDir() {
				continue
			}
		} else if !de.IsDir() {
			continue
		}

		candidates = append(candidates, hostDirCandidate{
			name:      name,
			lowerName: lowerName,
			path:      entryPath,
			isSymlink: isSymlink,
			hidden:    hidden,
		})
	}

	sortHostDirCandidates(candidates)

	truncated := false
	if len(candidates) > limit {
		candidates = candidates[:limit]
		truncated = true
	}

	// Delay .git stat probes until after sorting and truncation so large directories stay bounded.
	entries := make([]HostDirEntry, len(candidates))
	for i, cand := range candidates {
		entries[i] = HostDirEntry{
			Name:      cand.name,
			Path:      cand.path,
			IsGitRepo: isGitRepoDir(cand.path),
			IsSymlink: cand.isSymlink,
			Hidden:    cand.hidden,
		}
	}

	parentPath := ""
	if !isFilesystemRoot(targetPath) {
		parentPath = filepath.Dir(targetPath)
	}

	return BrowseHostDirsResult{
		Path:       targetPath,
		ParentPath: parentPath,
		HomePath:   homePath,
		IsGitRepo:  isGitRepoDir(targetPath),
		Entries:    entries,
		Truncated:  truncated,
	}, nil
}

// CreateHostDir creates a single empty directory directly inside an existing ParentPath using os.Mkdir.
func (m *Manager) CreateHostDir(ctx context.Context, req CreateHostDirRequest) (CreateHostDirResult, error) {
	if err := m.requireReady(); err != nil {
		return CreateHostDirResult{}, err
	}
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return CreateHostDirResult{}, err
	}
	if err := validateSingleDirName(req.Name); err != nil {
		return CreateHostDirResult{}, err
	}
	parentPath, err := m.resolveHostDirPath(req.ParentPath, false, m.optionalHomeDir())
	if err != nil {
		return CreateHostDirResult{}, err
	}

	info, err := os.Stat(parentPath)
	if err != nil {
		return CreateHostDirResult{}, classifyHostFSErr(err)
	}
	if !info.IsDir() {
		return CreateHostDirResult{}, fmt.Errorf("%w: parent path is not a directory", ErrNotDirectory)
	}

	targetPath := filepath.Join(parentPath, req.Name)
	//nolint:gosec // G301: #251 Q2 contract specifies 0755 for user-created local directories via single-layer os.Mkdir.
	if err := os.Mkdir(targetPath, hostDirPerm); err != nil {
		return CreateHostDirResult{}, classifyHostFSErr(err)
	}

	return CreateHostDirResult{
		Name:       req.Name,
		Path:       targetPath,
		ParentPath: parentPath,
		IsGitRepo:  false,
	}, nil
}

func (m *Manager) optionalHomeDir() string {
	home, err := m.homeDir()
	if err != nil {
		return ""
	}
	return filepath.Clean(home)
}

func (m *Manager) resolveHostDirPath(raw string, allowEmpty bool, homePath string) (string, error) {
	if raw == "" {
		if !allowEmpty {
			return "", fmt.Errorf("%w: directory path is required", ErrInvalidInput)
		}
		if homePath != "" {
			return homePath, nil
		}
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		return filepath.Clean(cwd), nil
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: path must be valid UTF-8", ErrInvalidInput)
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: path contains forbidden control characters", ErrInvalidInput)
	}
	if isHomeRelative(raw) {
		home, err := m.homeDir()
		if err != nil {
			return "", err
		}
		return expandHomeDirPath(home, raw), nil
	}
	isAbs := filepath.IsAbs(raw)
	if err := validateHostPlatformPath(raw, filepath.Separator, isAbs); err != nil {
		return "", err
	}
	if !isAbs {
		return "", fmt.Errorf("%w: directory path must be absolute", ErrInvalidInput)
	}
	return filepath.Clean(raw), nil
}

func expandHomeDirPath(home, raw string) string {
	return expandHomeDirPathForSep(home, raw, filepath.Separator)
}

func expandHomeDirPathForSep(home, raw string, sep rune) string {
	rest := raw[1:]
	if sep == '\\' {
		rest = strings.ReplaceAll(rest, `\`, "/")
	}
	trimmed := strings.TrimLeft(rest, "/")
	if trimmed == "" {
		return filepath.Clean(home)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" {
		return filepath.Clean(home)
	}
	if sep == '\\' {
		return filepath.Clean(filepath.Join(home, filepath.FromSlash(cleaned)))
	}
	return filepath.Clean(filepath.Join(home, cleaned))
}

func validateSingleDirName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: directory name must not be empty or whitespace", ErrInvalidInput)
	}
	if name == "." || name == ".." {
		return fmt.Errorf("%w: directory name must not be dot segments", ErrInvalidInput)
	}
	if strings.ContainsAny(name, `/\`) || filepath.VolumeName(name) != "" {
		return fmt.Errorf("%w: directory name must be a single segment", ErrInvalidInput)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("%w: directory name must be valid UTF-8", ErrInvalidInput)
	}
	for _, r := range name {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%w: directory name contains forbidden control characters", ErrInvalidInput)
		}
	}
	if len(name) > maxDirNameBytes {
		return fmt.Errorf("%w: directory name exceeds %d bytes", ErrInvalidInput, maxDirNameBytes)
	}
	return nil
}

func isGitRepoDir(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	return info.IsDir() || info.Mode().IsRegular()
}

func sortHostDirCandidates(candidates []hostDirCandidate) {
	slices.SortFunc(candidates, func(a, b hostDirCandidate) int {
		if a.hidden != b.hidden {
			if !a.hidden {
				return -1
			}
			return 1
		}
		if d := cmp.Compare(a.lowerName, b.lowerName); d != 0 {
			return d
		}
		return cmp.Compare(a.name, b.name)
	})
}

func classifyHostFSErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%w: %w", ErrFileNotFound, err)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("%w: %w", ErrPermissionDenied, err)
	case errors.Is(err, os.ErrExist):
		return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
	}
	if mapped := classifyHostPlatformErr(err); mapped != nil {
		return mapped
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "read-only file system"),
		strings.Contains(msg, "write protected"):
		return fmt.Errorf("%w: %w", ErrPermissionDenied, err)
	case strings.Contains(msg, "not a directory"),
		strings.Contains(msg, "directory name is invalid"):
		return fmt.Errorf("%w: %w", ErrNotDirectory, err)
	case strings.Contains(msg, "file name too long"),
		strings.Contains(msg, "too many levels of symbolic links"),
		strings.Contains(msg, "invalid argument"):
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	default:
		return err
	}
}
