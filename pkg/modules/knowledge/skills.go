package knowledge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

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

	maxSkillFileBytes int64 = 1 << 20
	skillTruncHint          = "\n[Skill index truncated due to L0 budget limit (max 50 entries / 8 KiB). Read additional SKILL.md files by local path when needed.]"
)

// SkillSource identifies one of the four real-disk skill origins.
type SkillSource string

const (
	// SkillSourceWorkspace scans <bound_workspace>/.agents/skills/<name>/SKILL.md.
	SkillSourceWorkspace SkillSource = "workspace"
	// SkillSourcePersonal scans <HomeDir>/skills/<name>/SKILL.md.
	SkillSourcePersonal SkillSource = "personal"
	// SkillSourcePack scans enabled pack skill directories in lexicographical pack_id order.
	SkillSourcePack SkillSource = "pack"
	// SkillSourceBuiltin scans <HomeDir>/builtin/skills/<name>/SKILL.md.
	SkillSourceBuiltin SkillSource = "builtin"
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
// by SHA-256 content fingerprint, skipping unchanged files, ignoring .gitkeep, and pruning removed files.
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
	if err := os.MkdirAll(absTarget, memoryDirPerm); err != nil {
		return fmt.Errorf("create builtin skill target directory: %w", err)
	}
	expected := make(map[string]struct{})
	if err := fs.WalkDir(builtinFS, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := c.Err(); err != nil || rel == "." || d.IsDir() || d.Name() == ".gitkeep" {
			return err
		}
		srcBytes, err := fs.ReadFile(builtinFS, rel)
		if err != nil {
			return fmt.Errorf("read builtin asset %s: %w", rel, err)
		}
		expected[rel] = struct{}{}
		dstPath := filepath.Join(absTarget, filepath.FromSlash(rel))
		if info, statErr := os.Lstat(dstPath); statErr == nil {
			if info.Mode().IsRegular() {
				if existing, rErr := os.ReadFile(dstPath); rErr == nil && ContentVersion(existing) == ContentVersion(srcBytes) { //nolint:gosec // dstPath anchored under absTarget
					return nil
				}
			} else if err := os.RemoveAll(dstPath); err != nil {
				return err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		return atomicWriteFile(dstPath, srcBytes)
	}); err != nil {
		return err
	}
	targetRoot, err := os.OpenRoot(absTarget)
	if err != nil {
		return fmt.Errorf("open builtin skill target directory: %w", err)
	}
	defer func() { _ = targetRoot.Close() }()
	var dirs []string
	if err := fs.WalkDir(targetRoot.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := c.Err(); err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, rel)
			return nil
		}
		if _, keep := expected[rel]; !keep {
			if err := targetRoot.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if entries, err := fs.ReadDir(targetRoot.FS(), dirs[i]); err == nil && len(entries) == 0 {
			_ = targetRoot.Remove(dirs[i])
		}
	}
	return nil
}

func scanFourSourceSkills(ctx context.Context, homeDir, boundDir string, packs []PackSkillSource) ([]SkillEntry, error) {
	if err := ctxOrBG(ctx).Err(); err != nil {
		return nil, err
	}
	type sourceSpec struct {
		source             SkillSource
		label, packID, dir string
	}
	var specs []sourceSpec
	if boundDir != "" {
		specs = append(specs, sourceSpec{SkillSourceWorkspace, "workspace", "", filepath.Join(boundDir, ".agents", "skills")})
	}
	if homeDir != "" {
		specs = append(specs, sourceSpec{SkillSourcePersonal, "personal", "", filepath.Join(homeDir, "skills")})
	}
	sortedPacks := slices.Clone(packs)
	slices.SortFunc(sortedPacks, func(a, b PackSkillSource) int { return cmp.Compare(a.PackID, b.PackID) })
	for _, p := range sortedPacks {
		if pid, dir := strings.TrimSpace(p.PackID), strings.TrimSpace(p.Dir); pid != "" && dir != "" {
			specs = append(specs, sourceSpec{SkillSourcePack, "pack:" + pid, pid, dir})
		}
	}
	if homeDir != "" {
		specs = append(specs, sourceSpec{SkillSourceBuiltin, "builtin", "", filepath.Join(homeDir, "builtin", "skills")})
	}

	seen := make(map[string]struct{})
	var out []SkillEntry
	for _, spec := range specs {
		if err := ctxOrBG(ctx).Err(); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(spec.dir)
		if err != nil {
			continue
		}
		var batch []SkillEntry
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), ".") || (!de.IsDir() && de.Type()&os.ModeSymlink == 0) {
				continue
			}
			skillPath := filepath.Join(spec.dir, de.Name(), "SKILL.md")
			data, _, err := readRegularBoundedStat(skillPath, maxSkillFileBytes)
			if err != nil {
				continue
			}
			name, desc, archived, ok := parseSkillFrontmatter(string(data))
			if !ok {
				continue
			}
			if _, exists := seen[name]; exists {
				continue
			}
			seen[name] = struct{}{}
			if absPath, err := filepath.Abs(skillPath); err == nil {
				skillPath = absPath
			}
			batch = append(batch, SkillEntry{Name: name, Description: desc, Source: spec.source, SourceLabel: spec.label, PackID: spec.packID, Path: filepath.Clean(skillPath), Archived: archived})
		}
		slices.SortFunc(batch, func(a, b SkillEntry) int { return cmp.Compare(a.Name, b.Name) })
		out = append(out, batch...)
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
	endIdx++
	for i := 1; i < endIdx; i++ {
		line := lines[i]
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, val, cut := strings.Cut(line, ":")
		if !cut {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch {
		case val == "|" || val == "|-" || val == ">" || val == ">-":
			var block []string
			indent, j, folded := -1, i+1, val[0] == '>'
			for ; j < endIdx; j++ {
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
			sep := "\n"
			if folded {
				sep = " "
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
	return name, desc, archived, name != "" && desc != ""
}

func formatSkillL0Index(entries []SkillEntry) string {
	var active []SkillEntry
	for _, e := range entries {
		if !e.Archived {
			active = append(active, e)
		}
	}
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
		line := fmt.Sprintf("- %s [%s] (%s): %s\n", item.Name, item.SourceLabel, item.Path, desc)
		budget := MaxSkillIndexBytes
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
	agentsPath := filepath.Join(boundDir, "AGENTS.md")
	data, info, err := readRegularBoundedStat(agentsPath, MaxAgentsMDBytes+4096)
	if err != nil {
		return "", AgentsMDStatus{}
	}
	content := string(data)
	if strings.TrimSpace(content) == "" {
		return "", AgentsMDStatus{Loaded: false, Path: agentsPath, SizeBytes: info.Size()}
	}
	body, truncated := truncateLinesAndBytes(content, MaxAgentsMDLines, MaxAgentsMDBytes, func(nextLine int) string {
		return fmt.Sprintf("\n\n[Truncated AGENTS.md at limit (%d lines / 32 KiB). Use read(\"AGENTS.md\", offset=%d) to continue reading.]", MaxAgentsMDLines, nextLine)
	})
	return "# Workspace Rules (AGENTS.md)\n" + strings.TrimRight(body, "\n"), AgentsMDStatus{Loaded: true, Path: agentsPath, SizeBytes: info.Size(), Truncated: truncated}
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
	if len(content) > maxBytes && hintFn != nil {
		effectiveMaxBytes = max(0, maxBytes-len(hintFn(len(rawLines)+1)))
	}
	var b strings.Builder
	kept, nextLine := 0, 1
	for _, line := range rawLines {
		if kept >= maxLines {
			break
		}
		if b.Len()+len(line) > effectiveMaxBytes {
			if kept == 0 && effectiveMaxBytes > 0 {
				n := min(len(line), effectiveMaxBytes)
				for n > 0 && !utf8.RuneStart(line[n]) {
					n--
				}
				if n == 0 {
					_, n = utf8.DecodeRuneInString(line)
				}
				b.WriteString(line[:n])
			}
			break
		}
		b.WriteString(line)
		kept++
		nextLine = kept + 1
	}
	out := strings.TrimRight(b.String(), "\n")
	if hintFn != nil {
		out += hintFn(nextLine)
	}
	return out, true
}

func readRegularBoundedStat(filePath string, maxBytes int64) ([]byte, fs.FileInfo, error) {
	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, filePath)
		}
		return nil, nil, err
	}
	f, err := os.Open(filePath) //nolint:gosec // explicit local skill or workspace AGENTS.md path
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	return data, info, err
}
