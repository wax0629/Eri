package knowledge

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SkillSource identifies one of the four real-disk skill origins.
type SkillSource string

const (
	// MaxSkillDescriptionRunes is the per-skill description truncation budget in the L0 index.
	MaxSkillDescriptionRunes = 240
	// MaxSkillIndexEntries is the maximum number of active skills included in the L0 index.
	MaxSkillIndexEntries = 50
	// MaxSkillIndexBytes is the total byte budget for the L0 skill index segment (8 KiB).
	MaxSkillIndexBytes = 8 * 1024
	// MaxAgentsMDLines is the maximum line budget for a bound workspace root AGENTS.md.
	MaxAgentsMDLines = 400
	// MaxAgentsMDBytes is the maximum byte budget for a bound workspace root AGENTS.md (32 KiB).
	MaxAgentsMDBytes = 32 * 1024
	// MaxMemoryIndexLines is the independent line budget for global or project MEMORY.md.
	MaxMemoryIndexLines = 200
	// MaxMemoryIndexBytes is the independent byte budget for global or project MEMORY.md (25 KiB).
	MaxMemoryIndexBytes = 25 * 1024
	// SkillSourceWorkspace scans <bound_workspace>/.agents/skills/<name>/SKILL.md.
	SkillSourceWorkspace SkillSource = "workspace"
	// SkillSourcePersonal scans <HomeDir>/skills/<name>/SKILL.md.
	SkillSourcePersonal SkillSource = "personal"
	// SkillSourcePack scans enabled pack skill directories in lexicographical pack_id order.
	SkillSourcePack SkillSource = "pack"
	// SkillSourceBuiltin scans <HomeDir>/builtin/skills/<name>/SKILL.md.
	SkillSourceBuiltin SkillSource = "builtin"

	maxSkillFileBytes int64 = 1 << 20
	skillTruncHint          = "\n[Skill index truncated due to L0 budget limit (max 50 entries / 8 KiB). Read additional SKILL.md files by local path when needed.]"
)

// PackSkillSource configures one enabled pack's read-only skill directory.
type PackSkillSource struct{ PackID, Dir string }

// WorkspaceDir describes the currently bound local workspace directory for a session or project.
type WorkspaceDir struct {
	Dir             string
	Bound, DirReady bool
}

// WorkspaceDirResolver resolves the active bound local workspace directory without exposing scratch dirs.
type WorkspaceDirResolver func(ctx context.Context, sessionID, projectID string) (WorkspaceDir, error)

// SkillEntry describes a deduplicated, effective SKILL.md discovered on local disk.
type SkillEntry struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Source      SkillSource `json:"source"`
	SourceLabel string      `json:"source_label"`
	PackID      string      `json:"pack_id,omitempty"`
	Path        string      `json:"path"`
	Archived    bool        `json:"archived"`
}

// AgentsMDStatus reports whether a bound workspace root AGENTS.md is active and loaded.
type AgentsMDStatus struct {
	Loaded    bool   `json:"loaded"`
	Path      string `json:"path,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ListSkillsRequest optionally scopes skill and AGENTS.md discovery to a session or project.
type ListSkillsRequest struct{ SessionID, ProjectID string }

// ListSkillsResult returns all effective deduplicated skills (including archived items) and AGENTS.md status.
type ListSkillsResult struct {
	Items    []SkillEntry   `json:"items"`
	AgentsMD AgentsMDStatus `json:"agents_md"`
}

// SyncBuiltinSkills idempotently synchronizes embedded builtin skill assets to targetDir
// by content fingerprint, skipping unchanged files, ignoring .gitkeep, and pruning removed files.
func SyncBuiltinSkills(ctx context.Context, builtinFS fs.FS, targetDir string) error {
	c := ctxOrBG(ctx)
	if err := c.Err(); err != nil {
		return err
	}
	if builtinFS == nil || strings.TrimSpace(targetDir) == "" {
		return fmt.Errorf("%w: builtin skill fs and target directory are required", ErrInvalidConfig)
	}
	absTarget, err := filepath.Abs(strings.TrimSpace(targetDir))
	if err != nil {
		return fmt.Errorf("%w: resolve target directory: %w", ErrInvalidConfig, err)
	}
	absTarget = filepath.Clean(absTarget)
	anchor, subSegs := absTarget, []string(nil)
	if parent := filepath.Dir(absTarget); parent != absTarget {
		anchor, subSegs = parent, []string{filepath.Base(absTarget)}
		if grand := filepath.Dir(parent); grand != parent {
			if _, gErr := os.Lstat(grand); gErr == nil {
				anchor, subSegs = grand, []string{filepath.Base(parent), filepath.Base(absTarget)}
			}
		}
	}
	targetRoot, targetDirPath, err := openNoSymlinkSubRoot(anchor, subSegs, true)
	if err != nil {
		return fmt.Errorf("open builtin skill target directory: %w", err)
	}
	defer func() { _ = targetRoot.Close() }()
	expected := make(map[string]struct{})
	if err := fs.WalkDir(builtinFS, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || rel == "." || d.IsDir() || d.Name() == ".gitkeep" {
			return walkErr
		}
		if err := c.Err(); err != nil {
			return err
		}
		srcBytes, err := fs.ReadFile(builtinFS, rel)
		if err != nil {
			return err
		}
		expected[rel] = struct{}{}
		parts, cur := strings.Split(rel, "/"), ""
		for _, seg := range parts[:len(parts)-1] {
			cur = path.Join(cur, seg)
			info, sErr := targetRoot.Lstat(cur)
			if sErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
				continue
			}
			if sErr == nil {
				if rErr := targetRoot.Remove(cur); rErr != nil {
					return rErr
				}
			} else if !errors.Is(sErr, os.ErrNotExist) {
				return sErr
			}
			if mErr := targetRoot.Mkdir(cur, memoryDirPerm); mErr != nil {
				return mErr
			}
		}
		if info, sErr := targetRoot.Lstat(rel); sErr == nil {
			switch {
			case info.Mode().IsRegular():
				if existing, _, rErr := readBoundedStat(targetRoot.Stat, targetRoot.Open, rel, int64(len(srcBytes))+1); rErr == nil && bytes.Equal(existing, srcBytes) {
					return nil
				}
			case info.IsDir():
				if err := pruneRoot(c, targetRoot, rel, nil); err != nil {
					return err
				}
			default:
				if err := targetRoot.Remove(rel); err != nil {
					return err
				}
			}
		} else if !errors.Is(sErr, os.ErrNotExist) {
			return sErr
		}
		dirRoot, dirPath := targetRoot, targetDirPath
		if parentRel := path.Dir(rel); parentRel != "." {
			subRoot, oErr := targetRoot.OpenRoot(parentRel)
			if oErr != nil {
				return oErr
			}
			defer func() { _ = subRoot.Close() }()
			dirRoot, dirPath = subRoot, filepath.Join(targetDirPath, filepath.FromSlash(parentRel))
		}
		return atomicWriteInDirRoot(dirRoot, dirPath, path.Base(rel), srcBytes)
	}); err != nil {
		return err
	}
	return pruneRoot(c, targetRoot, ".", expected)
}

func pruneRoot(ctx context.Context, root *os.Root, start string, keep map[string]struct{}) error {
	var dirs []string
	if err := fs.WalkDir(root.FS(), start, func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if rel != "." {
				dirs = append(dirs, rel)
			}
			return nil
		}
		if _, ok := keep[rel]; !ok {
			if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if entries, err := fs.ReadDir(root.FS(), dirs[i]); err == nil && len(entries) == 0 {
			_ = root.Remove(dirs[i])
		}
	}
	return nil
}

func scanFourSourceSkills(ctx context.Context, homeDir, boundDir string, packs []PackSkillSource) ([]SkillEntry, error) {
	if err := ctxOrBG(ctx).Err(); err != nil {
		return nil, err
	}
	type spec struct {
		source             SkillSource
		label, packID, dir string
	}
	var specs []spec
	if boundDir != "" {
		specs = append(specs, spec{SkillSourceWorkspace, "workspace", "", filepath.Join(boundDir, ".agents", "skills")})
	}
	if homeDir != "" {
		specs = append(specs, spec{SkillSourcePersonal, "personal", "", filepath.Join(homeDir, "skills")})
	}
	sortedPacks := slices.Clone(packs)
	slices.SortFunc(sortedPacks, func(a, b PackSkillSource) int { return cmp.Compare(a.PackID, b.PackID) })
	for _, p := range sortedPacks {
		if pid, dir := strings.TrimSpace(p.PackID), strings.TrimSpace(p.Dir); pid != "" && dir != "" {
			specs = append(specs, spec{SkillSourcePack, "pack:" + pid, pid, dir})
		}
	}
	if homeDir != "" {
		specs = append(specs, spec{SkillSourceBuiltin, "builtin", "", filepath.Join(homeDir, "builtin", "skills")})
	}
	seen, out := make(map[string]struct{}), []SkillEntry{}
	for _, sp := range specs {
		if err := ctxOrBG(ctx).Err(); err != nil {
			return nil, err
		}
		var wsRoot *os.Root
		entries, err := ([]fs.DirEntry)(nil), error(nil)
		if sp.source == SkillSourceWorkspace {
			if wsRoot, err = os.OpenRoot(boundDir); err == nil {
				entries, err = fs.ReadDir(wsRoot.FS(), ".agents/skills")
			}
		} else {
			entries, err = os.ReadDir(sp.dir)
		}
		var found []SkillEntry
		for _, de := range entries {
			if err != nil || strings.HasPrefix(de.Name(), ".") || (!de.IsDir() && de.Type()&os.ModeSymlink == 0) {
				continue
			}
			skillPath, data, rErr := filepath.Join(sp.dir, de.Name(), "SKILL.md"), []byte(nil), error(nil)
			if wsRoot != nil {
				data, _, rErr = readBoundedStat(wsRoot.Stat, wsRoot.Open, path.Join(".agents/skills", de.Name(), "SKILL.md"), maxSkillFileBytes)
			} else {
				data, _, rErr = readBoundedStat(os.Stat, os.Open, skillPath, maxSkillFileBytes)
			}
			name, desc, archived, ok := parseSkillFrontmatter(string(data))
			if rErr != nil || !ok {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			if absPath, aErr := filepath.Abs(skillPath); aErr == nil {
				skillPath = absPath
			}
			found = append(found, SkillEntry{Name: name, Description: desc, Source: sp.source, SourceLabel: sp.label, PackID: sp.packID, Path: filepath.Clean(skillPath), Archived: archived})
		}
		if wsRoot != nil {
			_ = wsRoot.Close()
		}
		slices.SortFunc(found, func(a, b SkillEntry) int { return cmp.Compare(a.Name, b.Name) })
		out = append(out, found...)
	}
	return out, nil
}

func parseSkillFrontmatter(raw string) (name, desc string, archived, ok bool) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimPrefix(raw, "\xef\xbb\xbf"), "\r\n", "\n"), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return "", "", false, false
	}
	endIdx := slices.IndexFunc(lines[1:], func(s string) bool { t := strings.TrimSpace(s); return t == "---" || t == "..." })
	if endIdx < 0 {
		return "", "", false, false
	}
	for i := 1; i <= endIdx; i++ {
		line := lines[i]
		key, val, cut := strings.Cut(line, ":")
		if !cut || len(line) == 0 || line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch {
		case val == "|" || val == "|-" || val == ">" || val == ">-":
			block, indent, sep, j := []string(nil), -1, "\n", i+1
			if val[0] == '>' {
				sep = " "
			}
			for ; j <= endIdx; j++ {
				if strings.TrimSpace(lines[j]) == "" {
					block = append(block, "")
					continue
				}
				lead := len(lines[j]) - len(strings.TrimLeft(lines[j], " \t"))
				if lead == 0 {
					break
				}
				if indent < 0 || lead < indent {
					indent = lead
				}
				block = append(block, lines[j][min(indent, len(lines[j])):])
			}
			val, i = strings.TrimSpace(strings.Join(block, sep)), j-1
		case len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"':
			if unq, err := strconv.Unquote(val); err == nil {
				val = unq
			} else {
				val = val[1 : len(val)-1]
			}
		case len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'':
			val = strings.ReplaceAll(val[1:len(val)-1], "''", "'")
		default:
			if idx := strings.Index(val, " #"); idx >= 0 {
				val = strings.TrimSpace(val[:idx])
			}
		}
		switch key {
		case "name":
			name = strings.TrimSpace(val)
		case "description":
			desc = strings.TrimSpace(val)
		case "archived":
			if b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(val))); err == nil {
				archived = b
			}
		}
	}
	return name, desc, archived, name != "" && desc != "" && strings.IndexFunc(name, unicode.IsControl) < 0
}

func formatSkillL0Index(entries []SkillEntry) string {
	active := slices.DeleteFunc(slices.Clone(entries), func(e SkillEntry) bool { return e.Archived })
	if len(active) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Available Skills\nUse `read` on the local SKILL.md path when a task matches a skill.\n")
	included, truncated := 0, false
	for idx, item := range active {
		if included >= MaxSkillIndexEntries {
			truncated = true
			break
		}
		desc := strings.Join(strings.Fields(item.Description), " ")
		if utf8.RuneCountInString(desc) > MaxSkillDescriptionRunes {
			desc = string([]rune(desc)[:MaxSkillDescriptionRunes-3]) + "..."
		}
		line, budget := fmt.Sprintf("- %s [%s] (%s): %s\n", item.Name, item.SourceLabel, item.Path, desc), MaxSkillIndexBytes
		if idx+1 < len(active) {
			budget -= len(skillTruncHint)
		}
		if b.Len()+len(line) > budget {
			truncated = true
			break
		}
		b.WriteString(line)
		included++
	}
	if truncated && b.Len()+len(skillTruncHint) <= MaxSkillIndexBytes {
		b.WriteString(skillTruncHint)
	}
	return strings.TrimRight(b.String(), "\n")
}

func loadRootAgentsMD(boundDir string) (string, AgentsMDStatus) {
	if boundDir == "" {
		return "", AgentsMDStatus{}
	}
	root, err := os.OpenRoot(boundDir)
	if err != nil {
		return "", AgentsMDStatus{}
	}
	defer func() { _ = root.Close() }()
	agentsPath := filepath.Join(boundDir, "AGENTS.md")
	data, info, err := readBoundedStat(root.Stat, root.Open, "AGENTS.md", MaxAgentsMDBytes+4096)
	if err != nil {
		return "", AgentsMDStatus{}
	}
	content := string(data)
	if strings.TrimSpace(content) == "" {
		return "", AgentsMDStatus{Loaded: false, Path: agentsPath, SizeBytes: info.Size()}
	}
	body, truncated := truncateLinesAndBytes(content, MaxAgentsMDLines, MaxAgentsMDBytes, func(n int) string {
		return fmt.Sprintf("\n\n[Truncated AGENTS.md at limit (%d lines / 32 KiB). Use read(\"AGENTS.md\", offset=%d) to continue reading.]", MaxAgentsMDLines, n)
	})
	return "# Workspace Rules (AGENTS.md)\n" + strings.TrimRight(body, "\r\n"), AgentsMDStatus{Loaded: true, Path: agentsPath, SizeBytes: info.Size(), Truncated: truncated}
}

func truncateLinesAndBytes(content string, maxLines, maxBytes int, hintFn func(nextLine int) string) (string, bool) {
	rawLines := strings.SplitAfter(content, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	if len(rawLines) <= maxLines && len(content) <= maxBytes {
		return content, false
	}
	effectiveMaxBytes := maxBytes
	if hintFn != nil {
		effectiveMaxBytes = max(0, maxBytes-len(hintFn(len(rawLines)+1)))
	}
	var b strings.Builder
	kept := 0
	for _, line := range rawLines {
		if kept >= maxLines || b.Len()+len(line) > effectiveMaxBytes {
			break
		}
		b.WriteString(line)
		kept++
	}
	out := strings.TrimRight(b.String(), "\r\n")
	if hintFn != nil {
		if hint := hintFn(kept + 1); out == "" {
			out = strings.TrimLeft(hint, "\n")
		} else {
			out += hint
		}
	}
	return out, true
}

func readBoundedStat(statFn func(string) (fs.FileInfo, error), openFn func(string) (*os.File, error), target string, maxBytes int64) ([]byte, fs.FileInfo, error) {
	info, err := statFn(target)
	if err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, target)
		}
		return nil, nil, err
	}
	f, err := openFn(target)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	return data, info, err
}
