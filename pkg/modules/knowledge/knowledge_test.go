package knowledge_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/internal/testkit/contract"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/knowledge"
)

func TestFileMemoryStore_ContractSuite(t *testing.T) {
	contract.RunMemoryStoreContract(t, func(t *testing.T, opts contract.MemoryStoreFactoryOptions) knowledge.MemoryStore {
		t.Helper()
		st, err := knowledge.NewFileMemoryStore(knowledge.FileMemoryStoreConfig{
			RootDir: filepath.Join(t.TempDir(), "memory"), KnownSecrets: opts.KnownSecrets,
			SessionProject: func(_ context.Context, sid string) (string, error) { return opts.SessionProjects[sid], nil },
		})
		assert(t, err == nil, "%v", err)
		return st
	})
}

func TestMemoryStore_URIsSymlinksSplitSecretAndMissingDraft(t *testing.T) {
	ctx, memRoot, dynKey := context.Background(), filepath.Join(t.TempDir(), "memory"), "dyn-provider-token-xyz987654321"
	st, err := knowledge.NewFileMemoryStore(knowledge.FileMemoryStoreConfig{RootDir: memRoot, KnownSecretsFunc: func() []string { return []string{dynKey} }})
	assert(t, err == nil, "%v", err)
	for _, tc := range []struct {
		raw       string
		wantScope knowledge.MemoryScope
		wantRel   string
		wantErr   bool
	}{
		{"memory://global/MEMORY.md", knowledge.ScopeGlobal, "MEMORY.md", false}, {"memory:project/topics/arch.md", knowledge.ScopeProject, "topics/arch.md", false},
		{"global/notes.md", knowledge.ScopeGlobal, "notes.md", false}, {"memory://other/a.md", "", "", true}, {"memory://memory:global/a.md", "", "", true},
		{"memory://global/.hidden.md", "", "", true}, {"memory://global/../escape.md", "", "", true}, {"memory://global/readme.txt", "", "", true},
	} {
		scope, rel, err := knowledge.ParseMemoryURI(tc.raw)
		assert(t, (tc.wantErr && errors.Is(err, knowledge.ErrInvalidPath)) || (!tc.wantErr && err == nil && scope == tc.wantScope && rel == tc.wantRel), "ParseMemoryURI(%q) = (%q, %q, %v)", tc.raw, scope, rel, err)
	}
	mustWriteMem(t, st, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "split.md", Content: "prefix sk-proj-PLACEHOLDER\n"})
	_, err = st.Edit(ctx, knowledge.EditMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "split.md", OldText: "PLACEHOLDER", NewText: "AbCdEfGhIjKlMnOpQrSt"})
	assert(t, errors.Is(err, knowledge.ErrSecretDetected), "Edit split secret err = %v", err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "dyn.md", Content: "key=" + dynKey})
	assert(t, errors.Is(err, knowledge.ErrSecretDetected), "Write dynamic secret err = %v", err)
	var vce *knowledge.VersionConflictError
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "sub/gone.md", Content: "recovered", ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
	assert(t, errors.As(err, &vce) && vce.Missing && strings.HasPrefix(vce.ConflictDraftPath, "sub/gone.conflict-"), "missing target draft err = %v", err)
	draft, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: vce.ConflictDraftPath})
	assert(t, err == nil && draft.Content == "recovered", "Read missing draft = (%+v, %v)", draft, err)

	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.md")
	mustWriteFile(t, outside, "secret")
	assert(t, os.Symlink(outside, filepath.Join(memRoot, "global", "link.md")) == nil, "symlink link.md")
	assert(t, os.Symlink(outsideDir, filepath.Join(memRoot, "global", "linkdir")) == nil, "symlink linkdir")
	for _, rel := range []string{"link.md", "linkdir/outside.md"} {
		_, err = st.Read(ctx, knowledge.ReadMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: rel})
		assert(t, errors.Is(err, knowledge.ErrInvalidPath), "Read(%q) symlink err = %v", rel, err)
		_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: rel, Content: "x"})
		assert(t, errors.Is(err, knowledge.ErrInvalidPath), "Write(%q) symlink err = %v", rel, err)
	}
	mustWriteFile(t, filepath.Join(memRoot, "global", "oversized.md"), strings.Repeat("x", int(knowledge.DefaultMaxMemoryFileBytes)+64))
	listed, err := st.List(ctx, knowledge.ListMemoryRequest{Scope: knowledge.ScopeGlobal})
	assert(t, err == nil && len(listed.Items) == 2, "List with symlink+oversized = (%d, %v), want 2", len(listed.Items), err)
}

func TestSyncBuiltinSkills_IdempotentAndCleanup(t *testing.T) {
	ctx, target, escapeDir := context.Background(), filepath.Join(t.TempDir(), "builtin", "skills"), t.TempDir()
	fsV1 := fstest.MapFS{
		".gitkeep":             {Data: []byte("placeholder")},
		"dream/SKILL.md":       {Data: []byte("---\nname: dream\ndescription: Nightly consolidation\n---\nbody\n")},
		"dream/scripts/run.sh": {Data: []byte("#!/bin/sh\necho ok\n")},
		"obsolete/SKILL.md":    {Data: []byte("---\nname: obsolete\ndescription: Old skill\n---\n")},
	}
	mustWriteFile(t, filepath.Join(target, "dream"), "stale regular file")
	assert(t, os.Symlink(escapeDir, filepath.Join(target, "obsolete")) == nil, "symlink obsolete")
	assert(t, knowledge.SyncBuiltinSkills(ctx, fsV1, target) == nil, "SyncBuiltinSkills v1")
	_, err := os.Stat(filepath.Join(escapeDir, "SKILL.md"))
	assert(t, errors.Is(err, os.ErrNotExist), "SyncBuiltinSkills followed symlink into escapeDir, err = %v", err)
	_, err = os.Stat(filepath.Join(target, ".gitkeep"))
	assert(t, errors.Is(err, os.ErrNotExist), ".gitkeep must be skipped, err = %v", err)
	dreamPath, past := filepath.Join(target, "dream", "SKILL.md"), time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	assert(t, os.Chtimes(dreamPath, past, past) == nil, "chtimes")
	assert(t, knowledge.SyncBuiltinSkills(ctx, fsV1, target) == nil, "SyncBuiltinSkills idempotent")
	info, err := os.Stat(dreamPath)
	assert(t, err == nil && info.ModTime().UTC().Equal(past), "unchanged file rewritten: info=%v err=%v", info, err)
	assert(t, knowledge.SyncBuiltinSkills(ctx, fstest.MapFS{
		".gitkeep":       {Data: []byte("placeholder")},
		"dream/SKILL.md": {Data: []byte("---\nname: dream\ndescription: Updated consolidation\n---\nbody2\n")},
	}, target) == nil, "SyncBuiltinSkills v2")
	_, err = os.Stat(filepath.Join(target, "obsolete"))
	assert(t, errors.Is(err, os.ErrNotExist), "stale dir should be pruned, err = %v", err)
	updated, err := os.ReadFile(dreamPath)
	assert(t, err == nil && strings.Contains(string(updated), "Updated consolidation"), "dream SKILL.md after v2 = (%q, %v)", string(updated), err)
}

func TestSkills_FourSourcePrecedenceArchivedAndBudget(t *testing.T) {
	ctx, home, ws := context.Background(), t.TempDir(), t.TempDir()
	packA, packB := filepath.Join(t.TempDir(), "pack-a"), filepath.Join(t.TempDir(), "pack-b")
	putSkill := func(base, dir, fm string) {
		mustWriteFile(t, filepath.Join(base, dir, "SKILL.md"), "---\n"+fm+"\n---\n")
	}
	for _, s := range [][3]string{
		{filepath.Join(home, "builtin", "skills"), "shared", "name: shared\ndescription: from builtin"},
		{filepath.Join(home, "builtin", "skills"), "pack-win", "name: pack-win\ndescription: from builtin"},
		{filepath.Join(home, "builtin", "skills"), "archived-by-ws", "name: archived-by-ws\ndescription: builtin active"},
		{filepath.Join(home, "builtin", "skills"), "broken", "name: missing-desc"},
		{filepath.Join(home, "builtin", "skills"), "ctrl-name", "name: |\n  bad\n  line\ndescription: multiline name"},
		{packB, "pack-win", "name: pack-win\ndescription: from pack beta"},
		{packA, "pack-win", "name: pack-win\ndescription: >\n  from pack\n  alpha wins"},
		{filepath.Join(home, "skills"), "shared", "name: shared\ndescription: from personal"},
		{filepath.Join(home, "skills"), "personal-only", "name: personal-only\ndescription: " + strings.Repeat("汉", 260)},
		{filepath.Join(ws, ".agents", "skills"), "shared", "name: shared\ndescription: from workspace"},
		{filepath.Join(ws, ".agents", "skills"), "archived-by-ws", "name: archived-by-ws\ndescription: hidden\narchived: true"},
	} {
		putSkill(s[0], s[1], s[2])
	}
	mod := mustNewModule(t, knowledge.ModuleConfig{
		HomeDir: home,
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
			return knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: true}, nil
		},
		PackSkills: []knowledge.PackSkillSource{{PackID: "beta", Dir: packB}, {PackID: "alpha", Dir: packA}},
	})
	listed, err := mod.ListSkills(ctx, knowledge.ListSkillsRequest{SessionID: "ses_1"})
	assert(t, err == nil, "ListSkills: %v", err)
	byName := make(map[string]knowledge.SkillEntry, len(listed.Items))
	for _, it := range listed.Items {
		byName[it.Name] = it
	}
	assert(t, byName["shared"].SourceLabel == "workspace" && byName["pack-win"].SourceLabel == "pack:alpha" && byName["pack-win"].Description == "from pack alpha wins" && byName["archived-by-ws"].Archived, "unexpected skill precedence: %+v", byName)
	_, hasBroken := byName["missing-desc"]
	assert(t, !hasBroken && len(listed.Items) == 4, "invalid/control-name skills should be skipped: %+v", byName)
	emptyRes, err := mustNewModule(t, knowledge.ModuleConfig{HomeDir: t.TempDir()}).ListSkills(ctx, knowledge.ListSkillsRequest{})
	assert(t, err == nil, "empty ListSkills: %v", err)
	rawJSON, err := json.Marshal(emptyRes)
	assert(t, err == nil && strings.Contains(string(rawJSON), `"items":[]`), "empty ListSkills JSON = (%s, %v)", string(rawJSON), err)

	l0 := mustBuildL1(t, mod, store.Session{ID: "ses_1"})[0]
	assert(t, !strings.Contains(l0, "archived-by-ws") && strings.Contains(l0, "shared [workspace]") && strings.Contains(l0, "pack-win [pack:alpha]"), "unexpected L0 index:\n%s", l0)
	for _, line := range strings.Split(l0, "\n") {
		if strings.HasPrefix(line, "- personal-only ") {
			_, desc, _ := strings.Cut(line, "): ")
			assert(t, utf8.RuneCountInString(desc) <= knowledge.MaxSkillDescriptionRunes && strings.HasSuffix(desc, "..."), "description rune count = %d", utf8.RuneCountInString(desc))
		}
	}

	budgetHome, budgetWS := t.TempDir(), t.TempDir()
	putSkill(filepath.Join(budgetWS, ".agents", "skills"), "ws-priority", "name: ws-priority\ndescription: highest priority")
	for i := range 60 {
		name := fmt.Sprintf("builtin-%02d", i)
		putSkill(filepath.Join(budgetHome, "builtin", "skills"), name, fmt.Sprintf("name: %s\ndescription: %s", name, strings.Repeat("d", 180)))
	}
	budgetMod := mustNewModule(t, knowledge.ModuleConfig{
		HomeDir: budgetHome,
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
			return knowledge.WorkspaceDir{Dir: budgetWS, Bound: true, DirReady: true}, nil
		},
	})
	seg1, seg2 := mustBuildL1(t, budgetMod, store.Session{ID: "ses_b1"})[0], mustBuildL1(t, budgetMod, store.Session{ID: "ses_b2"})[0]
	assert(t, seg1 == seg2 && len(seg1) <= knowledge.MaxSkillIndexBytes && strings.Contains(seg1, "ws-priority [workspace]") && strings.Contains(seg1, "Skill index truncated") && strings.Count(seg1, "\n- ") <= knowledge.MaxSkillIndexEntries, "L0 budget cap/determinism violated (len=%d)", len(seg1))
}

func TestAgentsMD_RootOnlyNoFallbackAndTruncation(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "CLAUDE.md"), "ignore claude")
	mustWriteFile(t, filepath.Join(ws, "GEMINI.md"), "ignore gemini")
	mustWriteFile(t, filepath.Join(ws, "sub", "AGENTS.md"), "ignore nested")
	wsState := knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: true}
	mod := mustNewModule(t, knowledge.ModuleConfig{
		HomeDir:      home,
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) { return wsState, nil },
	})
	assert(t, len(mustBuildL1(t, mod, store.Session{ID: "ses_a"})) == 0, "non-root or CLAUDE/GEMINI files must be ignored")

	outside := filepath.Join(t.TempDir(), "host-secret.txt")
	mustWriteFile(t, outside, "---\nname: leak\ndescription: host secret\n---\nTOP_SECRET_CRED")
	assert(t, os.Symlink(outside, filepath.Join(ws, "AGENTS.md")) == nil, "symlink AGENTS.md")
	assert(t, os.MkdirAll(filepath.Join(ws, ".agents", "skills", "leak"), 0o750) == nil, "mkdir leak")
	assert(t, os.Symlink(outside, filepath.Join(ws, ".agents", "skills", "leak", "SKILL.md")) == nil, "symlink leak skill")
	mod.InvalidateSession("ses_a")
	assert(t, len(mustBuildL1(t, mod, store.Session{ID: "ses_a"})) == 0, "escaping workspace symlinks must be blocked")
	listed, err := mod.ListSkills(context.Background(), knowledge.ListSkillsRequest{SessionID: "ses_a"})
	assert(t, err == nil && len(listed.Items) == 0 && !listed.AgentsMD.Loaded, "escaping workspace symlinks leaked: %+v, %v", listed, err)
	assert(t, os.Remove(filepath.Join(ws, "AGENTS.md")) == nil, "remove symlink AGENTS.md")

	var longAgents strings.Builder
	for i := 1; i <= 450; i++ {
		fmt.Fprintf(&longAgents, "rule-line-%03d: keep invariants strict\n", i)
	}
	mustWriteFile(t, filepath.Join(ws, "AGENTS.md"), longAgents.String())
	mod.InvalidateSession("ses_a")
	segs := mustBuildL1(t, mod, store.Session{ID: "ses_a"})
	assert(t, len(segs) == 1 && strings.Contains(segs[0], "rule-line-400") && !strings.Contains(segs[0], "rule-line-401") && strings.Contains(segs[0], `read("AGENTS.md", offset=401)`), "AGENTS.md 400-line truncation failed")
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: false}
	assert(t, len(mustBuildL1(t, mod, store.Session{ID: "ses_a"})) == 0, "Bound && !DirReady must skip AGENTS.md")
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: false, DirReady: true}
	assert(t, len(mustBuildL1(t, mod, store.Session{ID: "ses_scratch"})) == 0, "unbound scratch dir must not load AGENTS.md")
}

func TestModule_Layer1OrderMemoryTruncationAndSessionLock(t *testing.T) {
	home, ws1, ws2 := t.TempDir(), t.TempDir(), t.TempDir()
	mustWriteFile(t, filepath.Join(ws1, "AGENTS.md"), "ws1-rules\n")
	mustWriteFile(t, filepath.Join(ws2, "AGENTS.md"), "ws2-rules\n")
	mustWriteFile(t, filepath.Join(home, "skills", "go-check", "SKILL.md"), "---\nname: go-check\ndescription: Run go test\n---\n")

	var wsMu sync.RWMutex
	wsState, wsErr := knowledge.WorkspaceDir{Dir: ws1, Bound: true, DirReady: true}, error(nil)
	setWS := func(st knowledge.WorkspaceDir, err error) {
		wsMu.Lock()
		wsState, wsErr = st, err
		wsMu.Unlock()
	}
	mod := mustNewModule(t, knowledge.ModuleConfig{
		HomeDir: home,
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
			wsMu.RLock()
			defer wsMu.RUnlock()
			return wsState, wsErr
		},
	})
	setWS(wsState, store.ErrNotFound)
	_, err := mod.ListSkills(context.Background(), knowledge.ListSkillsRequest{SessionID: "ses_missing"})
	assert(t, errors.Is(err, store.ErrNotFound), "ListSkills must propagate resolver error, got %v", err)
	_, err = mod.BuildContext(context.Background(), core.ContextHookInput{Session: store.Session{ID: "ses_missing"}})
	assert(t, errors.Is(err, store.ErrNotFound), "BuildContext must propagate resolver error, got %v", err)
	setWS(knowledge.WorkspaceDir{Dir: ws1, Bound: true, DirReady: true}, nil)

	var longGlobal, wideProject strings.Builder
	for i := 1; i <= 201; i++ {
		fmt.Fprintf(&longGlobal, "g-%03d:%s\r\n", i, strings.Repeat("a", 119))
		if i <= 100 {
			fmt.Fprintf(&wideProject, "proj-row-%03d: %s\n", i, strings.Repeat("p", 300))
		}
	}
	gWrite := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: longGlobal.String()})
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "topics/detail.md", Content: "topic-never-autoinjected\n"})
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeProject, ProjectID: "prj_1", RelPath: "MEMORY.md", Content: wideProject.String()})

	ses1 := store.Session{ID: "ses_1", ProjectID: "prj_1"}
	s1 := mustBuildL1(t, mod, ses1)
	_, gBody, _ := strings.Cut(s1[2], "\n")
	assert(t, len(s1) == 4 && strings.HasPrefix(s1[0], "# Available Skills") && strings.HasPrefix(s1[1], "# Workspace Rules (AGENTS.md)") &&
		strings.HasPrefix(s1[2], "# Global Memory (memory://global/MEMORY.md)") && strings.HasPrefix(s1[3], "# Project Memory (memory://project/MEMORY.md)") &&
		!strings.Contains(strings.Join(s1, "\n"), "topic-never-autoinjected") && len(gBody) <= knowledge.MaxMemoryIndexBytes &&
		!strings.Contains(gBody, "\r\n\n") && strings.Contains(s1[3], "25 KiB"), "Layer 1 order or MEMORY.md truncation failed (gBody=%d)", len(gBody))

	g2Write := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "brand-new-memory-v2\n", ExpectedVersion: gWrite.Version})
	assert(t, mustBuildL1(t, mod, ses1)[2] == s1[2], "active session Layer 1 must stay locked across disk MEMORY.md edits")
	assert(t, strings.Contains(mustBuildL1(t, mod, store.Session{ID: "ses_new", ProjectID: "prj_1"})[2], "brand-new-memory-v2"), "new session should inherit updated MEMORY.md")
	setWS(knowledge.WorkspaceDir{Dir: ws2, Bound: true, DirReady: true}, nil)
	rb := mustBuildL1(t, mod, ses1)
	assert(t, strings.Contains(rb[1], "ws2-rules") && strings.Contains(rb[2], "brand-new-memory-v2"), "rebound workspace must refresh Layer 1")
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "post-compact-v3\n", ExpectedVersion: g2Write.Version})
	mod.InvalidateSession("ses_1")
	assert(t, strings.Contains(mustBuildL1(t, mod, ses1)[2], "post-compact-v3"), "InvalidateSession must refresh Layer 1")

	mustWriteFile(t, filepath.Join(home, "memory", "global", "MEMORY.md"), "big-head\n"+strings.Repeat("z", int(knowledge.DefaultMaxMemoryFileBytes)+1024))
	outsideMem := filepath.Join(t.TempDir(), "ext.md")
	mustWriteFile(t, outsideMem, "never-inject")
	projMem := filepath.Join(home, "memory", "projects", "prj_1", "MEMORY.md")
	assert(t, os.Remove(projMem) == nil && os.Symlink(outsideMem, projMem) == nil, "replace project MEMORY.md with symlink")
	mod.InvalidateSession("ses_1")
	degraded := mustBuildL1(t, mod, ses1)
	assert(t, len(degraded) == 3 && strings.Contains(degraded[2], "big-head") && !strings.Contains(strings.Join(degraded, "\n"), "never-inject"), "oversized/symlink MEMORY.md should degrade gracefully, got %d segs", len(degraded))

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 20 {
				if id%2 == 0 {
					mod.InvalidateSession("ses_1")
				} else if _, err := mod.BuildContext(context.Background(), core.ContextHookInput{Session: ses1}); err != nil {
					t.Errorf("concurrent BuildContext: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestModuleOption_CoreRuntimeIntegration(t *testing.T) {
	_, err := core.New(core.WithHome(t.TempDir()), knowledge.ModuleOption(nil))
	assert(t, errors.Is(err, knowledge.ErrInvalidConfig), "ModuleOption(nil) err = %v", err)
	home := t.TempDir()
	rt, err := core.New(core.WithHome(home), knowledge.ModuleOption(mustNewModule(t, knowledge.ModuleConfig{HomeDir: home})))
	assert(t, err == nil, "core.New: %v", err)
	defer func() { _ = rt.Close() }()
	assert(t, slices.Contains(rt.Capabilities().Modules, knowledge.CapabilityModule), "Capabilities().Modules = %v", rt.Capabilities().Modules)
}

func assert(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func mustNewModule(t *testing.T, cfg knowledge.ModuleConfig) *knowledge.Module {
	t.Helper()
	mod, err := knowledge.NewModule(cfg)
	assert(t, err == nil, "%v", err)
	return mod
}

func mustBuildL1(t *testing.T, mod *knowledge.Module, ses store.Session) []string {
	t.Helper()
	c, err := mod.BuildContext(context.Background(), core.ContextHookInput{Session: ses})
	assert(t, err == nil, "%v", err)
	return c.Layer1Segments
}

func mustWriteMem(t *testing.T, st knowledge.MemoryStore, req knowledge.WriteMemoryRequest) knowledge.WriteMemoryResult {
	t.Helper()
	res, err := st.Write(context.Background(), req)
	assert(t, err == nil, "%v", err)
	return res
}

func mustWriteFile(t *testing.T, filePath, content string) {
	t.Helper()
	assert(t, os.MkdirAll(filepath.Dir(filePath), 0o750) == nil, "mkdir %s", filePath)
	assert(t, os.WriteFile(filePath, []byte(content), 0o600) == nil, "write %s", filePath)
}
