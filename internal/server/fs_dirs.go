package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/modules/workspace"
)

const maxRecentParentShortcuts = 3

type hostDirShortcutDTO struct {
	Label string `json:"label"`
	Path  string `json:"path"`
	Kind  string `json:"kind"`
}

type hostDirEntryDTO struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsGitRepo bool   `json:"is_git_repo"`
	IsSymlink bool   `json:"is_symlink"`
	Hidden    bool   `json:"hidden"`
}

type hostDirsResponse struct {
	Path       string               `json:"path"`
	ParentPath string               `json:"parent_path"`
	HomePath   string               `json:"home_path"`
	IsGitRepo  bool                 `json:"is_git_repo"`
	Shortcuts  []hostDirShortcutDTO `json:"shortcuts"`
	Entries    []hostDirEntryDTO    `json:"entries"`
	Truncated  bool                 `json:"truncated"`
}

var errLoneSurrogateEscape = errors.New("invalid lone UTF-16 surrogate escape")

// strictStringField rejects unpaired UTF-16 surrogate escapes that encoding/json would silently turn into U+FFFD.
type strictStringField struct {
	set   bool
	null  bool
	value string
}

func (f *strictStringField) UnmarshalJSON(data []byte) error {
	f.set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		f.null = true
		f.value = ""
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		if hasLoneJSONSurrogate(trimmed[1 : len(trimmed)-1]) {
			return errLoneSurrogateEscape
		}
	}
	f.null = false
	return json.Unmarshal(trimmed, &f.value)
}

func hasLoneJSONSurrogate(inner []byte) bool {
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' {
			continue
		}
		if i+1 >= len(inner) {
			return false
		}
		if inner[i+1] != 'u' {
			i++
			continue
		}
		u1, ok := parseJSONHex4(inner[i+2:])
		if !ok {
			i++
			continue
		}
		i += 5
		if u1 >= 0xDC00 && u1 <= 0xDFFF {
			return true
		}
		if u1 >= 0xD800 && u1 <= 0xDBFF {
			if i+6 >= len(inner) || inner[i+1] != '\\' || inner[i+2] != 'u' {
				return true
			}
			u2, ok2 := parseJSONHex4(inner[i+3:])
			if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
				return true
			}
			i += 6
		}
	}
	return false
}

func parseJSONHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	v, err := strconv.ParseUint(string(b[:4]), 16, 16)
	if err != nil {
		return 0, false
	}
	return uint16(v), true
}

type createHostDirRequest struct {
	ParentPath strictStringField `json:"parent_path"`
	Name       strictStringField `json:"name"`
}

type createHostDirResponse struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	ParentPath string `json:"parent_path"`
	IsGitRepo  bool   `json:"is_git_repo"`
}

type browseHostDirsQuery struct {
	path       string
	showHidden bool
	prefix     string
	limit      int
}

func (s *Server) handleBrowseHostDirs(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	q, err := parseBrowseHostDirsQuery(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	res, err := mgr.BrowseHostDirs(r.Context(), workspace.BrowseHostDirsRequest{
		Path:       q.path,
		ShowHidden: q.showHidden,
		Prefix:     q.prefix,
		Limit:      q.limit,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	shortcuts, err := buildHostDirShortcuts(r.Context(), mgr, res.HomePath)
	if err != nil {
		writeAPIError(w, err)
		return
	}

	entries := make([]hostDirEntryDTO, len(res.Entries))
	for i := range res.Entries {
		e := res.Entries[i]
		entries[i] = hostDirEntryDTO{
			Name:      e.Name,
			Path:      e.Path,
			IsGitRepo: e.IsGitRepo,
			IsSymlink: e.IsSymlink,
			Hidden:    e.Hidden,
		}
	}

	writeJSON(w, http.StatusOK, hostDirsResponse{
		Path:       res.Path,
		ParentPath: res.ParentPath,
		HomePath:   res.HomePath,
		IsGitRepo:  res.IsGitRepo,
		Shortcuts:  shortcuts,
		Entries:    entries,
		Truncated:  res.Truncated,
	})
}

func (s *Server) handleCreateHostDir(w http.ResponseWriter, r *http.Request) {
	mgr, err := s.workspaceManager()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	req, err := decodeJSONObject[createHostDirRequest](w, r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if !req.ParentPath.set || req.ParentPath.null || strings.TrimSpace(req.ParentPath.value) == "" {
		writeAPIError(w, invalidFieldError("parent_path", "parent_path must be a non-empty string"))
		return
	}
	if !req.Name.set || req.Name.null || strings.TrimSpace(req.Name.value) == "" {
		writeAPIError(w, invalidFieldError("name", "name must be a non-empty string"))
		return
	}
	res, err := mgr.CreateHostDir(r.Context(), workspace.CreateHostDirRequest{
		ParentPath: req.ParentPath.value,
		Name:       req.Name.value,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, createHostDirResponse{
		Name:       res.Name,
		Path:       res.Path,
		ParentPath: res.ParentPath,
		IsGitRepo:  res.IsGitRepo,
	})
}

func parseBrowseHostDirsQuery(r *http.Request) (browseHostDirsQuery, error) {
	var out browseHostDirsQuery
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return out, nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return browseHostDirsQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "invalid query string", nil)
	}
	for _, k := range slices.Sorted(maps.Keys(q)) {
		if len(q[k]) > 1 {
			switch k {
			case "path", "show_hidden", "prefix", "limit":
				return browseHostDirsQuery{}, invalidFieldError(k, fmt.Sprintf("%s query parameter must not be repeated", k))
			default:
				return browseHostDirsQuery{}, newAPIError(http.StatusBadRequest, ErrCodeInvalidInput, "query parameter must not be repeated", nil)
			}
		}
	}
	if val, ok, err := singleQueryValue(q, "path"); err != nil {
		return browseHostDirsQuery{}, err
	} else if ok {
		if !utf8.ValidString(val) || strings.ContainsAny(val, "\x00\r\n") {
			return browseHostDirsQuery{}, invalidFieldError("path", "path contains invalid encoding or control characters")
		}
		out.path = val
	}
	if val, ok, err := singleQueryValue(q, "show_hidden"); err != nil {
		return browseHostDirsQuery{}, err
	} else if ok {
		switch val {
		case "true":
			out.showHidden = true
		case "false":
			out.showHidden = false
		default:
			return browseHostDirsQuery{}, invalidFieldError("show_hidden", "show_hidden must be true or false")
		}
	}
	if val, ok, err := singleQueryValue(q, "prefix"); err != nil {
		return browseHostDirsQuery{}, err
	} else if ok {
		if !utf8.ValidString(val) || strings.ContainsRune(val, '\x00') {
			return browseHostDirsQuery{}, invalidFieldError("prefix", "prefix contains invalid encoding or NUL bytes")
		}
		out.prefix = val
	}
	if val, ok, err := singleQueryValue(q, "limit"); err != nil {
		return browseHostDirsQuery{}, err
	} else if ok {
		n, parseErr := strconv.Atoi(val)
		if parseErr != nil || n < 1 || n > workspace.MaxBrowseDirsLimit {
			return browseHostDirsQuery{}, newAPIError(
				http.StatusBadRequest,
				ErrCodeInvalidInput,
				fmt.Sprintf("limit must be an integer between 1 and %d", workspace.MaxBrowseDirsLimit),
				map[string]any{"field": "limit", "min": 1, "max": workspace.MaxBrowseDirsLimit},
			)
		}
		out.limit = n
	}
	return out, nil
}

type recentParentAgg struct {
	path      string
	info      os.FileInfo
	count     int
	latestMod time.Time
}

func buildHostDirShortcuts(ctx context.Context, mgr *workspace.Manager, homePath string) ([]hostDirShortcutDTO, error) {
	shortcuts := make([]hostDirShortcutDTO, 0, 4+maxRecentParentShortcuts)
	seenInfos := make([]os.FileInfo, 0, 4)

	addIfDir := func(label, rawPath, kind string) {
		if rawPath == "" {
			return
		}
		cleanPath := filepath.Clean(rawPath)
		info, err := os.Stat(cleanPath)
		if err != nil || !info.IsDir() || matchesAnyDirInfo(seenInfos, info) {
			return
		}
		seenInfos = append(seenInfos, info)
		shortcuts = append(shortcuts, hostDirShortcutDTO{Label: label, Path: cleanPath, Kind: kind})
	}

	if homePath != "" {
		addIfDir("Home", homePath, "home")
		addIfDir("Desktop", filepath.Join(homePath, "Desktop"), "desktop")
		addIfDir("Documents", filepath.Join(homePath, "Documents"), "documents")
		addIfDir("Downloads", filepath.Join(homePath, "Downloads"), "downloads")
	}

	bindings, err := mgr.ListProjectBindings(ctx)
	if err != nil {
		return nil, err
	}
	type parentProbe struct {
		info os.FileInfo
		ok   bool
	}
	probeByParent := make(map[string]parentProbe)
	var recent []*recentParentAgg
	for _, b := range bindings {
		cleanRoot := filepath.Clean(b.RootPath)
		parent := filepath.Dir(cleanRoot)
		if parent == cleanRoot {
			continue
		}
		probe, cached := probeByParent[parent]
		if !cached {
			if info, statErr := os.Stat(parent); statErr == nil && info.IsDir() {
				probe = parentProbe{info: info, ok: true}
			}
			probeByParent[parent] = probe
		}
		if !probe.ok || matchesAnyDirInfo(seenInfos, probe.info) {
			continue
		}
		var agg *recentParentAgg
		for _, existing := range recent {
			if os.SameFile(existing.info, probe.info) {
				agg = existing
				break
			}
		}
		if agg == nil {
			recent = append(recent, &recentParentAgg{path: parent, info: probe.info, count: 1, latestMod: b.UpdatedAt})
			continue
		}
		agg.count++
		if b.UpdatedAt.After(agg.latestMod) {
			agg.latestMod = b.UpdatedAt
			agg.path = parent
		}
	}

	slices.SortFunc(recent, func(a, b *recentParentAgg) int {
		if d := cmp.Compare(b.count, a.count); d != 0 {
			return d
		}
		if a.latestMod.After(b.latestMod) {
			return -1
		}
		if b.latestMod.After(a.latestMod) {
			return 1
		}
		return cmp.Compare(a.path, b.path)
	})

	if len(recent) > maxRecentParentShortcuts {
		recent = recent[:maxRecentParentShortcuts]
	}
	for _, item := range recent {
		shortcuts = append(shortcuts, hostDirShortcutDTO{
			Label: shortcutBaseLabel(item.path),
			Path:  item.path,
			Kind:  "recent_parent",
		})
	}
	return shortcuts, nil
}

func matchesAnyDirInfo(seen []os.FileInfo, target os.FileInfo) bool {
	for _, existing := range seen {
		if os.SameFile(existing, target) {
			return true
		}
	}
	return false
}

func shortcutBaseLabel(cleanPath string) string {
	if filepath.Dir(cleanPath) == cleanPath {
		return cleanPath
	}
	base := filepath.Base(cleanPath)
	if base == "" || base == "." {
		return cleanPath
	}
	return base
}
