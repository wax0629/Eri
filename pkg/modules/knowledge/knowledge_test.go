package knowledge_test

import (
	"context"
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
		mustOK(t, err)
		return st
	})
}

func TestMemoryStore_URIsSymlinksSplitSecretAndMissingDraft(t *testing.T) {
	ctx, memRoot, dynKey := context.Background(), filepath.Join(t.TempDir(), "memory"), "dyn-provider-token-xyz987654321"
	st, err := knowledge.NewFileMemoryStore(knowledge.FileMemoryStoreConfig{
		RootDir: memRoot, KnownSecretsFunc: func() []string { return []string{dynKey} },
	})
	mustOK(t, err)
	for _, tc := range []struct {
		raw       string
		wantScope knowledge.MemoryScope
		wantRel   string
		wantErr   bool
	}{
		{"memory://global/MEMORY.md", knowledge.ScopeGlobal, "MEMORY.md", false},
		{"memory:project/topics/arch.md", knowledge.ScopeProject, "topics/arch.md", false},
		{"global/notes.md", knowledge.ScopeGlobal, "notes.md", false},
		{"memory://other/a.md", "", "", true}, {"memory://global/.hidden.md", "", "", true},
		{"memory://global/../escape.md", "", "", true}, {"memory://global/readme.txt", "", "", true},
	} {
		scope, rel, err := knowledge.ParseMemoryURI(tc.raw)
		if (tc.wantErr && !errors.Is(err, knowledge.ErrInvalidPath)) || (!tc.wantErr && (err != nil || scope != tc.wantScope || rel != tc.wantRel)) {
			t.Errorf("ParseMemoryURI(%q) = (%q, %q, %v)", tc.raw, scope, rel, err)
		}
	}

	mustWriteMem(t, st, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "split.md", Content: "prefix sk-proj-PLACEHOLDER\n"})
	if _, err := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "split.md", OldText: "PLACEHOLDER", NewText: "AbCdEfGhIjKlMnOpQrSt"}); !errors.Is(err, knowledge.ErrSecretDetected) {
		t.Fatalf("Edit split secret err = %v", err)
	}
	if _, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "dyn.md", Content: "key=" + dynKey}); !errors.Is(err, knowledge.ErrSecretDetected) {
		t.Fatalf("Write dynamic secret err = %v", err)
	}
	var vce *knowledge.VersionConflictError
	if _, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "sub/gone.md", Content: "recovered", ExpectedVersion: "sha256:stale", SaveConflictDraft: true}); !errors.As(err, &vce) || !vce.Missing || !strings.HasPrefix(vce.ConflictDraftPath, "sub/gone.conflict-") {
		t.Fatalf("missing target draft err = %v", err)
	}
	if draft, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: vce.ConflictDraftPath}); err != nil || draft.Content != "recovered" {
		t.Fatalf("Read missing draft = (%+v, %v)", draft, err)
	}

	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.md")
	mustWriteFile(t, outside, "secret")
	mustOK(t, os.Symlink(outside, filepath.Join(memRoot, "global", "link.md")))
	mustOK(t, os.Symlink(outsideDir, filepath.Join(memRoot, "global", "linkdir")))
	for _, rel := range []string{"link.md", "linkdir/outside.md"} {
		if _, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: rel}); !errors.Is(err, knowledge.ErrInvalidPath) {
			t.Fatalf("Read(%q) symlink err = %v", rel, err)
		}
		if _, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: rel, Content: "x"}); !errors.Is(err, knowledge.ErrInvalidPath) {
			t.Fatalf("Write(%q) symlink err = %v", rel, err)
		}
	}
}

func TestSyncBuiltinSkills_IdempotentAndCleanup(t *testing.T) {
	ctx, target := context.Background(), filepath.Join(t.TempDir(), "builtin", "skills")
	fsV1 := fstest.MapFS{
		".gitkeep":             {Data: []byte("placeholder")},
		"dream/SKILL.md":       {Data: []byte("---\nname: dream\ndescription: Nightly consolidation\n---\nbody\n")},
		"dream/scripts/run.sh": {Data: []byte("#!/bin/sh\necho ok\n")},
		"obsolete/SKILL.md":    {Data: []byte("---\nname: obsolete\ndescription: Old skill\n---\n")},
	}
	mustOK(t, knowledge.SyncBuiltinSkills(ctx, fsV1, target))
	if _, err := os.Stat(filepath.Join(target, ".gitkeep")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".gitkeep must be skipped, err = %v", err)
	}
	dreamPath, past := filepath.Join(target, "dream", "SKILL.md"), time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	mustOK(t, os.Chtimes(dreamPath, past, past))
	mustOK(t, knowledge.SyncBuiltinSkills(ctx, fsV1, target))
	if info, err := os.Stat(dreamPath); err != nil || !info.ModTime().UTC().Equal(past) {
		t.Fatalf("unchanged file rewritten: info=%v err=%v", info, err)
	}
	mustOK(t, knowledge.SyncBuiltinSkills(ctx, fstest.MapFS{
		".gitkeep":       {Data: []byte("placeholder")},
		"dream/SKILL.md": {Data: []byte("---\nname: dream\ndescription: Updated consolidation\n---\nbody2\n")},
	}, target))
	if _, err := os.Stat(filepath.Join(target, "obsolete")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale dir should be pruned, err = %v", err)
	}
	if updated, err := os.ReadFile(dreamPath); err != nil || !strings.Contains(string(updated), "Updated consolidation") {
		t.Fatalf("dream SKILL.md after v2 = (%q, %v)", string(updated), err)
	}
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
	mustOK(t, err)
	byName := make(map[string]knowledge.SkillEntry, len(listed.Items))
	for _, it := range listed.Items {
		byName[it.Name] = it
	}
	if byName["shared"].SourceLabel != "workspace" || byName["pack-win"].SourceLabel != "pack:alpha" || byName["pack-win"].Description != "from pack alpha wins" || !byName["archived-by-ws"].Archived {
		t.Fatalf("unexpected skill precedence: %+v", byName)
	}
	if _, ok := byName["missing-desc"]; ok {
		t.Fatal("invalid skill missing description should be skipped")
	}

	l0 := mustBuildL1(t, mod, store.Session{ID: "ses_1"})[0]
	if strings.Contains(l0, "archived-by-ws") || !strings.Contains(l0, "shared [workspace]") || !strings.Contains(l0, "pack-win [pack:alpha]") {
		t.Fatalf("unexpected L0 index:\n%s", l0)
	}
	for _, line := range strings.Split(l0, "\n") {
		if strings.HasPrefix(line, "- personal-only ") {
			_, desc, _ := strings.Cut(line, "): ")
			if utf8.RuneCountInString(desc) > knowledge.MaxSkillDescriptionRunes || !strings.HasSuffix(desc, "...") {
				t.Fatalf("description rune count = %d, want <= %d", utf8.RuneCountInString(desc), knowledge.MaxSkillDescriptionRunes)
			}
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
	if seg1 != seg2 || len(seg1) > knowledge.MaxSkillIndexBytes || !strings.Contains(seg1, "ws-priority [workspace]") || !strings.Contains(seg1, "Skill index truncated") || strings.Count(seg1, "\n- ") > knowledge.MaxSkillIndexEntries {
		t.Fatalf("L0 budget cap/determinism violated (len=%d)", len(seg1))
	}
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
	if segs := mustBuildL1(t, mod, store.Session{ID: "ses_a"}); len(segs) != 0 {
		t.Fatalf("non-root or CLAUDE/GEMINI files must be ignored, got %v", segs)
	}
	var longAgents strings.Builder
	for i := 1; i <= 450; i++ {
		fmt.Fprintf(&longAgents, "rule-line-%03d: keep invariants strict\n", i)
	}
	mustWriteFile(t, filepath.Join(ws, "AGENTS.md"), longAgents.String())
	mod.InvalidateSession("ses_a")
	if segs := mustBuildL1(t, mod, store.Session{ID: "ses_a"}); len(segs) != 1 || !strings.Contains(segs[0], "rule-line-400") || strings.Contains(segs[0], "rule-line-401") || !strings.Contains(segs[0], `read("AGENTS.md", offset=401)`) {
		t.Fatalf("AGENTS.md 400-line truncation failed")
	}
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: false}
	if len(mustBuildL1(t, mod, store.Session{ID: "ses_a"})) != 0 {
		t.Fatal("Bound && !DirReady must skip AGENTS.md without fallback")
	}
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: false, DirReady: true}
	if len(mustBuildL1(t, mod, store.Session{ID: "ses_scratch"})) != 0 {
		t.Fatal("unbound scratch dir must not load AGENTS.md")
	}
}

func TestModule_Layer1OrderMemoryTruncationAndSessionLock(t *testing.T) {
	home, ws1, ws2 := t.TempDir(), t.TempDir(), t.TempDir()
	mustWriteFile(t, filepath.Join(ws1, "AGENTS.md"), "ws1-rules\n")
	mustWriteFile(t, filepath.Join(ws2, "AGENTS.md"), "ws2-rules\n")
	mustWriteFile(t, filepath.Join(home, "skills", "go-check", "SKILL.md"), "---\nname: go-check\ndescription: Run go test\n---\n")

	var (
		wsMu    sync.RWMutex
		wsState = knowledge.WorkspaceDir{Dir: ws1, Bound: true, DirReady: true}
	)
	mod := mustNewModule(t, knowledge.ModuleConfig{
		HomeDir: home,
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
			wsMu.RLock()
			defer wsMu.RUnlock()
			return wsState, nil
		},
	})
	var longGlobal, wideProject strings.Builder
	for i := 1; i <= 230; i++ {
		fmt.Fprintf(&longGlobal, "global-line-%03d\n", i)
	}
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&wideProject, "proj-row-%03d: %s\n", i, strings.Repeat("p", 300))
	}
	gWrite := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: longGlobal.String()})
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "topics/detail.md", Content: "topic-never-autoinjected\n"})
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeProject, ProjectID: "prj_1", RelPath: "MEMORY.md", Content: wideProject.String()})

	ses1 := store.Session{ID: "ses_1", ProjectID: "prj_1"}
	s1 := mustBuildL1(t, mod, ses1)
	if len(s1) != 4 || !strings.HasPrefix(s1[0], "# Available Skills") || !strings.HasPrefix(s1[1], "# Workspace Rules (AGENTS.md)") ||
		!strings.HasPrefix(s1[2], "# Global Memory (memory://global/MEMORY.md)") || !strings.HasPrefix(s1[3], "# Project Memory (memory://project/MEMORY.md)") ||
		strings.Contains(strings.Join(s1, "\n"), "topic-never-autoinjected") || !strings.Contains(s1[2], "global-line-200") ||
		strings.Contains(s1[2], "global-line-201") || len(s1[3]) > knowledge.MaxMemoryIndexBytes+128 || !strings.Contains(s1[3], "25 KiB") {
		t.Fatal("Layer 1 order or MEMORY.md truncation check failed")
	}

	g2Write := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "brand-new-memory-v2\n", ExpectedVersion: gWrite.Version})
	if mustBuildL1(t, mod, ses1)[2] != s1[2] {
		t.Fatal("active session Layer 1 must stay locked across disk MEMORY.md edits")
	}
	if !strings.Contains(mustBuildL1(t, mod, store.Session{ID: "ses_new", ProjectID: "prj_1"})[2], "brand-new-memory-v2") {
		t.Fatal("new session should inherit updated MEMORY.md")
	}
	wsMu.Lock()
	wsState = knowledge.WorkspaceDir{Dir: ws2, Bound: true, DirReady: true}
	wsMu.Unlock()
	if rb := mustBuildL1(t, mod, ses1); !strings.Contains(rb[1], "ws2-rules") || !strings.Contains(rb[2], "brand-new-memory-v2") {
		t.Fatal("rebound workspace must refresh Layer 1")
	}
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "post-compact-v3\n", ExpectedVersion: g2Write.Version})
	mod.InvalidateSession("ses_1")
	if !strings.Contains(mustBuildL1(t, mod, ses1)[2], "post-compact-v3") {
		t.Fatal("InvalidateSession must refresh Layer 1")
	}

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
	if _, err := core.New(core.WithHome(t.TempDir()), knowledge.ModuleOption(nil)); !errors.Is(err, knowledge.ErrInvalidConfig) {
		t.Fatalf("ModuleOption(nil) err = %v", err)
	}
	home := t.TempDir()
	rt, err := core.New(core.WithHome(home), knowledge.ModuleOption(mustNewModule(t, knowledge.ModuleConfig{HomeDir: home})))
	mustOK(t, err)
	defer func() { _ = rt.Close() }()
	if !slices.Contains(rt.Capabilities().Modules, knowledge.CapabilityModule) {
		t.Fatalf("Capabilities().Modules = %v", rt.Capabilities().Modules)
	}
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustNewModule(t *testing.T, cfg knowledge.ModuleConfig) *knowledge.Module {
	t.Helper()
	mod, err := knowledge.NewModule(cfg)
	mustOK(t, err)
	return mod
}

func mustBuildL1(t *testing.T, mod *knowledge.Module, ses store.Session) []string {
	t.Helper()
	c, err := mod.BuildContext(context.Background(), core.ContextHookInput{Session: ses})
	mustOK(t, err)
	return c.Layer1Segments
}

func mustWriteMem(t *testing.T, st knowledge.MemoryStore, req knowledge.WriteMemoryRequest) knowledge.WriteMemoryResult {
	t.Helper()
	res, err := st.Write(context.Background(), req)
	mustOK(t, err)
	return res
}

func mustWriteFile(t *testing.T, filePath, content string) {
	t.Helper()
	mustOK(t, os.MkdirAll(filepath.Dir(filePath), 0o750))
	mustOK(t, os.WriteFile(filePath, []byte(content), 0o600))
}
