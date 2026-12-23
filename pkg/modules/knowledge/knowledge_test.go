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
	"sync/atomic"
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

func TestMemoryStore_URIsSymlinksIsolationExpansionAndCaseLock(t *testing.T) {
	ctx, memRoot, dynKey, g, p := context.Background(), filepath.Join(t.TempDir(), "memory"), "k9x4m2", knowledge.ScopeGlobal, knowledge.ScopeProject
	st, err := knowledge.NewFileMemoryStore(knowledge.FileMemoryStoreConfig{RootDir: memRoot, KnownSecretsFunc: func() []string { return []string{dynKey} }})
	assert(t, err == nil, "%v", err)
	for _, tc := range []struct {
		raw, rel string
		sc       knowledge.MemoryScope
		bad      bool
	}{
		{"memory://global/MEMORY.md", "MEMORY.md", g, false}, {"memory:project/topics/arch.md", "topics/arch.md", p, false},
		{"global/notes.md", "notes.md", g, false}, {"memory://other/a.md", "", "", true}, {"memory://memory:global/a.md", "", "", true},
		{"memory://global/.hidden.md", "", "", true}, {"memory://global/../escape.md", "", "", true}, {"memory://global/readme.txt", "", "", true},
		{"memory://global/a#1.md", "", "", true}, {"memory://global/a?1.md", "", "", true},
	} {
		sc, rel, uErr := knowledge.ParseMemoryURI(tc.raw)
		assert(t, (tc.bad && errors.Is(uErr, knowledge.ErrInvalidPath)) || (!tc.bad && uErr == nil && sc == tc.sc && rel == tc.rel), "URI %q=(%q,%q,%v)", tc.raw, sc, rel, uErr)
	}
	mustWriteMem(t, st, knowledge.WriteMemoryRequest{Scope: g, RelPath: "split.md", Content: "prefix sk-proj-PLACEHOLDER\n"})
	_, e1 := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "split.md", OldText: "PLACEHOLDER", NewText: "AbCdEfGhIjKlMnOpQrSt"})
	_, e2 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "dyn.md", Content: "key=" + dynKey})
	assert(t, errors.Is(e1, knowledge.ErrSecretDetected) && errors.Is(e2, knowledge.ErrSecretDetected), "secret errs=(%v,%v)", e1, e2)
	var vce *knowledge.VersionConflictError
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "sub/gone.md", Content: "recovered", ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
	assert(t, errors.As(err, &vce) && vce.Missing && strings.HasPrefix(vce.ConflictDraftPath, "sub/gone.conflict-"), "missing draft err=%v", err)
	draft, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: vce.ConflictDraftPath})
	assert(t, err == nil && draft.Content == "recovered", "read draft")

	outDir := t.TempDir()
	outFile := filepath.Join(outDir, "outside.md")
	mustWriteFile(t, outFile, "secret")
	assert(t, os.Symlink(outFile, filepath.Join(memRoot, "global", "link.md")) == nil && os.Symlink(outDir, filepath.Join(memRoot, "global", "linkdir")) == nil, "symlinks")
	for _, rel := range []string{"link.md", "linkdir/outside.md"} {
		_, rErr := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: rel})
		_, wErr := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: rel, Content: "x"})
		assert(t, errors.Is(rErr, knowledge.ErrInvalidPath) && errors.Is(wErr, knowledge.ErrInvalidPath), "symlink %q", rel)
	}
	mustWriteFile(t, filepath.Join(memRoot, "global", "oversized.md"), strings.Repeat("x", int(knowledge.DefaultMaxMemoryFileBytes)+64))
	mustWriteFile(t, filepath.Join(memRoot, "global", `bad\name.md`), "bs")
	mustWriteFile(t, filepath.Join(memRoot, "global", "bad#hash.md"), "hash")
	listed, err := st.List(ctx, knowledge.ListMemoryRequest{Scope: g})
	assert(t, err == nil && len(listed.Items) == 2, "List filtered=(%d,%v)", len(listed.Items), err)

	mustWriteMem(t, st, knowledge.WriteMemoryRequest{Scope: p, ProjectID: "prj_b", RelPath: "MEMORY.md", Content: "secret-b\n"})
	assert(t, os.Symlink(filepath.Join(memRoot, "projects", "prj_b"), filepath.Join(memRoot, "projects", "prj_a")) == nil, "cross-project symlink")
	_, lErr := st.List(ctx, knowledge.ListMemoryRequest{Scope: p, ProjectID: "prj_a"})
	_, rErr := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: p, ProjectID: "prj_a", RelPath: "MEMORY.md"})
	_, wErr := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, ProjectID: "prj_a", RelPath: "MEMORY.md", Content: "x"})
	assert(t, errors.Is(lErr, knowledge.ErrInvalidPath) && errors.Is(rErr, knowledge.ErrInvalidPath) && errors.Is(wErr, knowledge.ErrInvalidPath), "cross-project blocked")

	small, err := knowledge.NewFileMemoryStore(knowledge.FileMemoryStoreConfig{RootDir: filepath.Join(t.TempDir(), "sm"), MaxFileBytes: 1024})
	assert(t, err == nil, "%v", err)
	sw := mustWriteMem(t, small, knowledge.WriteMemoryRequest{Scope: g, RelPath: "a.md", Content: strings.Repeat("a", 512)})
	_, err = small.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "a.md", OldText: "a", NewText: strings.Repeat("b", 10), ReplaceAll: true, ExpectedVersion: sw.Version})
	assert(t, errors.Is(err, knowledge.ErrInvalidInput), "replace_all expansion")

	st2, err := knowledge.NewFileMemoryStore(knowledge.FileMemoryStoreConfig{RootDir: memRoot})
	assert(t, err == nil, "%v", err)
	cw := mustWriteMem(t, st, knowledge.WriteMemoryRequest{Scope: g, RelPath: "Note.md", Content: "seed\n"})
	var cwg sync.WaitGroup
	var cWins, cConf atomic.Int32
	gate := make(chan struct{})
	runAlias := func(fn func() error) {
		defer cwg.Done()
		<-gate
		if opErr := fn(); opErr == nil {
			cWins.Add(1)
		} else if errors.Is(opErr, knowledge.ErrVersionConflict) {
			cConf.Add(1)
		}
	}
	cwg.Add(2)
	go runAlias(func() error {
		_, e := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "Note.md", Content: "w0\n", ExpectedVersion: cw.Version})
		return e
	})
	go runAlias(func() error {
		_, e := st2.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "note.md", OldText: "seed", NewText: "w1", ExpectedVersion: cw.Version})
		return e
	})
	close(gate)
	cwg.Wait()
	if f1, e1 := os.Stat(filepath.Join(memRoot, "global", "Note.md")); e1 == nil {
		if f2, e2 := os.Stat(filepath.Join(memRoot, "global", "note.md")); e2 == nil && os.SameFile(f1, f2) {
			assert(t, cWins.Load() == 1 && cConf.Load() == 1, "case-alias race: wins=%d conf=%d", cWins.Load(), cConf.Load())
		}
	}
}

func TestSyncBuiltinSkills_IdempotentCleanupAndSymlinkRootGuard(t *testing.T) {
	ctx, target, escapeDir := context.Background(), filepath.Join(t.TempDir(), "builtin", "skills"), t.TempDir()
	fsV1 := fstest.MapFS{
		".gitkeep": {Data: []byte("p")}, "dream/SKILL.md": {Data: []byte("---\nname: dream\ndescription: Nightly\n---\nbody\n")},
		"dream/scripts/run.sh": {Data: []byte("#!/bin/sh\necho ok\n")}, "obsolete/SKILL.md": {Data: []byte("---\nname: obsolete\ndescription: Old\n---\n")},
	}
	mustWriteFile(t, filepath.Join(target, "dream"), "stale file")
	assert(t, os.Symlink(escapeDir, filepath.Join(target, "obsolete")) == nil && knowledge.SyncBuiltinSkills(ctx, fsV1, target) == nil, "sync v1")
	_, e1 := os.Stat(filepath.Join(escapeDir, "SKILL.md"))
	_, e2 := os.Stat(filepath.Join(target, ".gitkeep"))
	assert(t, errors.Is(e1, os.ErrNotExist) && errors.Is(e2, os.ErrNotExist), "escape/gitkeep")
	dreamPath, past := filepath.Join(target, "dream", "SKILL.md"), time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	assert(t, os.Chtimes(dreamPath, past, past) == nil && knowledge.SyncBuiltinSkills(ctx, fsV1, target) == nil, "idempotent sync")
	info, err := os.Stat(dreamPath)
	assert(t, err == nil && info.ModTime().UTC().Equal(past), "unchanged mtime")
	assert(t, knowledge.SyncBuiltinSkills(ctx, fstest.MapFS{".gitkeep": {Data: []byte("p")}, "dream/SKILL.md": {Data: []byte("---\nname: dream\ndescription: Updated\n---\n")}}, target) == nil, "sync v2")
	_, err = os.Stat(filepath.Join(target, "obsolete"))
	updated, rErr := os.ReadFile(dreamPath)
	assert(t, errors.Is(err, os.ErrNotExist) && rErr == nil && strings.Contains(string(updated), "Updated"), "v2 prune/update")

	home := t.TempDir()
	personalSkill := filepath.Join(home, "skills", "mine", "SKILL.md")
	mustWriteFile(t, personalSkill, "---\nname: mine\ndescription: keep\n---\n")
	assert(t, os.MkdirAll(filepath.Join(home, "builtin"), 0o750) == nil && os.Symlink(filepath.Join(home, "skills"), filepath.Join(home, "builtin", "skills")) == nil, "symlink root")
	assert(t, errors.Is(knowledge.SyncBuiltinSkills(ctx, fstest.MapFS{".gitkeep": {Data: []byte("")}}, filepath.Join(home, "builtin", "skills")), knowledge.ErrInvalidPath), "symlink root rejected")
	_, err = os.Stat(personalSkill)
	assert(t, err == nil, "personal skill preserved")
}

func TestSkills_FourSourcePrecedenceArchivedAndBudget(t *testing.T) {
	ctx, home, ws := context.Background(), t.TempDir(), t.TempDir()
	packA, packB, biDir, pDir, wsDir := filepath.Join(t.TempDir(), "pack-a"), filepath.Join(t.TempDir(), "pack-b"), filepath.Join(home, "builtin", "skills"), filepath.Join(home, "skills"), filepath.Join(ws, ".agents", "skills")
	putSkill := func(base, dir, fm string) {
		mustWriteFile(t, filepath.Join(base, dir, "SKILL.md"), "---\n"+fm+"\n---\n")
	}
	for _, s := range [][3]string{
		{biDir, "shared", "name: shared\ndescription: builtin"}, {biDir, "pack-win", "name: pack-win\ndescription: builtin"},
		{biDir, "archived-by-ws", "name: archived-by-ws\ndescription: active"}, {biDir, "broken", "name: missing-desc"},
		{biDir, "ctrl", "name: |\n  bad\n  line\ndescription: ctrl"}, {packB, "pack-win", "name: pack-win\ndescription: beta"},
		{packA, "pack-win", "name: pack-win\ndescription: >\n  from pack\n  alpha wins"}, {pDir, "shared", "name: shared\ndescription: personal"},
		{pDir, "personal-only", "name: personal-only\ndescription: " + strings.Repeat("汉", 260)},
		{wsDir, "shared", "name: shared\ndescription: ws"}, {wsDir, "archived-by-ws", "name: archived-by-ws\ndescription: hidden\narchived: true"},
	} {
		putSkill(s[0], s[1], s[2])
	}
	mod := newMod(t, knowledge.ModuleConfig{HomeDir: home, WorkspaceDir: wsStatic(ws), PackSkills: []knowledge.PackSkillSource{{PackID: "beta", Dir: packB}, {PackID: "alpha", Dir: packA}}})
	listed, err := mod.ListSkills(ctx, knowledge.ListSkillsRequest{SessionID: "ses_1"})
	assert(t, err == nil && len(listed.Items) == 4, "ListSkills=(%d,%v)", len(listed.Items), err)
	byName := make(map[string]knowledge.SkillEntry, len(listed.Items))
	for _, it := range listed.Items {
		byName[it.Name] = it
	}
	assert(t, byName["shared"].SourceLabel == "workspace" && byName["pack-win"].SourceLabel == "pack:alpha" && byName["pack-win"].Description == "from pack alpha wins" && byName["archived-by-ws"].Archived, "precedence")
	emptyRes, err := newMod(t, knowledge.ModuleConfig{HomeDir: t.TempDir()}).ListSkills(ctx, knowledge.ListSkillsRequest{})
	rawJSON, jErr := json.Marshal(emptyRes)
	assert(t, err == nil && jErr == nil && strings.Contains(string(rawJSON), `"items":[]`), "empty items:[]")
	l0 := buildL1(t, mod, store.Session{ID: "ses_1"})[0]
	assert(t, !strings.Contains(l0, "archived-by-ws") && strings.Contains(l0, "shared [workspace]") && strings.Contains(l0, "pack-win [pack:alpha]"), "L0")
	for _, line := range strings.Split(l0, "\n") {
		if strings.HasPrefix(line, "- personal-only ") {
			_, desc, _ := strings.Cut(line, "): ")
			assert(t, utf8.RuneCountInString(desc) <= knowledge.MaxSkillDescriptionRunes && strings.HasSuffix(desc, "..."), "desc runes")
		}
	}
	budgetHome, budgetWS := t.TempDir(), t.TempDir()
	putSkill(filepath.Join(budgetWS, ".agents", "skills"), "ws-priority", "name: ws-priority\ndescription: highest")
	for i := range 60 {
		name := fmt.Sprintf("builtin-%02d", i)
		putSkill(filepath.Join(budgetHome, "builtin", "skills"), name, fmt.Sprintf("name: %s\ndescription: %s", name, strings.Repeat("d", 180)))
	}
	budgetMod := newMod(t, knowledge.ModuleConfig{HomeDir: budgetHome, WorkspaceDir: wsStatic(budgetWS)})
	seg1, seg2 := buildL1(t, budgetMod, store.Session{ID: "ses_b1"})[0], buildL1(t, budgetMod, store.Session{ID: "ses_b2"})[0]
	assert(t, seg1 == seg2 && len(seg1) <= knowledge.MaxSkillIndexBytes && strings.Contains(seg1, "ws-priority [workspace]") && strings.Contains(seg1, "Skill index truncated") && strings.Count(seg1, "\n- ") <= knowledge.MaxSkillIndexEntries, "L0 budget")
}

func TestAgentsMD_RootOnlySymlinkTrailingSpaceAndWholeLineTruncation(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	for _, p := range []string{"CLAUDE.md", "GEMINI.md", "sub/AGENTS.md"} {
		mustWriteFile(t, filepath.Join(ws, p), "ignore")
	}
	wsState := knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: true}
	mod := newMod(t, knowledge.ModuleConfig{HomeDir: home, WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) { return wsState, nil }})
	assert(t, len(buildL1(t, mod, store.Session{ID: "ses_a"})) == 0, "non-root ignored")

	outside := filepath.Join(t.TempDir(), "host-secret.txt")
	mustWriteFile(t, outside, "---\nname: leak\ndescription: host secret\n---\nTOP_SECRET_CRED")
	assert(t, os.Symlink(outside, filepath.Join(ws, "AGENTS.md")) == nil && os.MkdirAll(filepath.Join(ws, ".agents", "skills", "leak"), 0o750) == nil && os.Symlink(outside, filepath.Join(ws, ".agents", "skills", "leak", "SKILL.md")) == nil, "leak symlinks")
	mod.InvalidateSession("ses_a")
	listed, err := mod.ListSkills(context.Background(), knowledge.ListSkillsRequest{SessionID: "ses_a"})
	assert(t, err == nil && len(buildL1(t, mod, store.Session{ID: "ses_a"})) == 0 && len(listed.Items) == 0 && !listed.AgentsMD.Loaded && os.Remove(filepath.Join(ws, "AGENTS.md")) == nil, "escaping symlinks blocked")

	var longAgents strings.Builder
	for i := 1; i <= 450; i++ {
		fmt.Fprintf(&longAgents, "rule-line-%03d: keep invariants strict\n", i)
	}
	mustWriteFile(t, filepath.Join(ws, "AGENTS.md"), longAgents.String())
	mod.InvalidateSession("ses_a")
	segs := buildL1(t, mod, store.Session{ID: "ses_a"})
	assert(t, len(segs) == 1 && strings.Contains(segs[0], "rule-line-400") && !strings.Contains(segs[0], "rule-line-401") && strings.Contains(segs[0], `read("AGENTS.md", offset=401)`), "400-line truncation")
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: false}
	assert(t, len(buildL1(t, mod, store.Session{ID: "ses_a"})) == 0, "missing dir skips")
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: false, DirReady: true}
	assert(t, len(buildL1(t, mod, store.Session{ID: "ses_scratch"})) == 0, "scratch skips")

	mustWriteFile(t, filepath.Join(ws, "AGENTS.md"), strings.Repeat("x", knowledge.MaxAgentsMDBytes+64)+"\n")
	wsState = knowledge.WorkspaceDir{Dir: ws, Bound: true, DirReady: true}
	mod.InvalidateSession("ses_a")
	oneLine := buildL1(t, mod, store.Session{ID: "ses_a"})
	assert(t, len(oneLine) == 1 && !strings.Contains(oneLine[0], "xxxx") && strings.Contains(oneLine[0], `offset=1`), "whole-line truncation")

	base := t.TempDir()
	mustWriteFile(t, filepath.Join(base, "proj", "AGENTS.md"), "WRONG_DIR")
	mustWriteFile(t, filepath.Join(base, "proj ", "AGENTS.md"), "TRAILING_SPACE_OK")
	wsState = knowledge.WorkspaceDir{Dir: filepath.Join(base, "proj "), Bound: true, DirReady: true}
	mod.InvalidateSession("ses_a")
	assert(t, strings.Contains(buildL1(t, mod, store.Session{ID: "ses_a"})[0], "TRAILING_SPACE_OK"), "trailing space preserved")
	wsState = knowledge.WorkspaceDir{Dir: "relative/dir", Bound: true, DirReady: true}
	_, err = mod.BuildContext(context.Background(), core.ContextHookInput{Session: store.Session{ID: "ses_rel"}})
	assert(t, errors.Is(err, knowledge.ErrInvalidConfig), "relative dir err=%v", err)
}

func TestModule_Layer1OrderDegradationAndSessionBarrierLock(t *testing.T) {
	home, ws1, ws2, g, p := t.TempDir(), t.TempDir(), t.TempDir(), knowledge.ScopeGlobal, knowledge.ScopeProject
	mustWriteFile(t, filepath.Join(ws1, "AGENTS.md"), "ws1-rules\n")
	mustWriteFile(t, filepath.Join(ws2, "AGENTS.md"), "ws2-rules\n")
	mustWriteFile(t, filepath.Join(home, "skills", "go-check", "SKILL.md"), "---\nname: go-check\ndescription: Run go test\n---\n")

	var wsMu sync.RWMutex
	wsState, wsErr := knowledge.WorkspaceDir{Dir: ws1, Bound: true, DirReady: true}, error(nil)
	setWS := func(st knowledge.WorkspaceDir, err error) { wsMu.Lock(); wsState, wsErr = st, err; wsMu.Unlock() }
	mod := newMod(t, knowledge.ModuleConfig{
		HomeDir: home,
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
			wsMu.RLock()
			defer wsMu.RUnlock()
			return wsState, wsErr
		},
	})
	setWS(wsState, store.ErrNotFound)
	_, e1 := mod.ListSkills(context.Background(), knowledge.ListSkillsRequest{SessionID: "ses_missing"})
	_, e2 := mod.BuildContext(context.Background(), core.ContextHookInput{Session: store.Session{ID: "ses_missing"}})
	assert(t, errors.Is(e1, store.ErrNotFound) && errors.Is(e2, store.ErrNotFound), "resolver errs")
	setWS(knowledge.WorkspaceDir{Dir: ws1, Bound: true, DirReady: true}, nil)

	var longGlobal, wideProject strings.Builder
	for i := 1; i <= 201; i++ {
		fmt.Fprintf(&longGlobal, "g-%03d:%s\r\n", i, strings.Repeat("a", 119))
		if i <= 100 {
			fmt.Fprintf(&wideProject, "proj-row-%03d: %s\n", i, strings.Repeat("p", 300))
		}
	}
	gWrite := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: g, RelPath: "MEMORY.md", Content: longGlobal.String()})
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: g, RelPath: "topics/detail.md", Content: "topic-never-autoinjected\n"})
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: p, ProjectID: "prj_1", RelPath: "MEMORY.md", Content: wideProject.String()})

	ses1 := store.Session{ID: "ses_1", ProjectID: "prj_1"}
	s1 := buildL1(t, mod, ses1)
	_, gBody, _ := strings.Cut(s1[2], "\n")
	assert(t, len(s1) == 4 && strings.HasPrefix(s1[0], "# Available Skills") && strings.HasPrefix(s1[1], "# Workspace Rules (AGENTS.md)") &&
		strings.HasPrefix(s1[2], "# Global Memory (memory://global/MEMORY.md)") && strings.HasPrefix(s1[3], "# Project Memory (memory://project/MEMORY.md)") &&
		!strings.Contains(strings.Join(s1, "\n"), "topic-never-autoinjected") && len(gBody) <= knowledge.MaxMemoryIndexBytes &&
		!strings.Contains(gBody, "\r\n\n") && strings.Contains(s1[3], "25 KiB"), "Layer 1 order/truncation")

	g2Write := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: g, RelPath: "MEMORY.md", Content: "brand-new-memory-v2\n", ExpectedVersion: gWrite.Version})
	assert(t, buildL1(t, mod, ses1)[2] == s1[2] && strings.Contains(buildL1(t, mod, store.Session{ID: "ses_new", ProjectID: "prj_1"})[2], "brand-new-memory-v2"), "session lock/inherit")
	setWS(knowledge.WorkspaceDir{Dir: ws2, Bound: true, DirReady: true}, nil)
	rb := buildL1(t, mod, ses1)
	assert(t, strings.Contains(rb[1], "ws2-rules") && strings.Contains(rb[2], "brand-new-memory-v2"), "rebound refresh")
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: g, RelPath: "MEMORY.md", Content: "post-compact-v3\n", ExpectedVersion: g2Write.Version})
	mod.InvalidateSession("ses_1")
	assert(t, strings.Contains(buildL1(t, mod, ses1)[2], "post-compact-v3"), "invalidate refresh")

	mustWriteFile(t, filepath.Join(home, "memory", "global", "MEMORY.md"), "big-head\n"+strings.Repeat("z", int(knowledge.DefaultMaxMemoryFileBytes)+1024))
	outsideMem, projMem := filepath.Join(t.TempDir(), "ext.md"), filepath.Join(home, "memory", "projects", "prj_1", "MEMORY.md")
	mustWriteFile(t, outsideMem, "never-inject")
	assert(t, os.Remove(projMem) == nil && os.Symlink(outsideMem, projMem) == nil, "proj symlink")
	mod.InvalidateSession("ses_1")
	degraded := buildL1(t, mod, ses1)
	assert(t, len(degraded) == 3 && strings.Contains(degraded[2], "big-head") && !strings.Contains(strings.Join(degraded, "\n"), "never-inject"), "degraded")
	if os.Geteuid() != 0 {
		gPath := filepath.Join(home, "memory", "global", "MEMORY.md")
		assert(t, os.Remove(projMem) == nil, "rm proj")
		mustWriteFile(t, gPath, "small-unreadable\n")
		mustWriteFile(t, projMem, "proj-survives\n")
		assert(t, os.Chmod(gPath, 0o000) == nil, "chmod 000")
		t.Cleanup(func() { _ = os.Chmod(gPath, 0o600) })
		mod.InvalidateSession("ses_1")
		permSegs := buildL1(t, mod, ses1)
		_, pErr := mod.Memory().Read(context.Background(), knowledge.ReadMemoryRequest{Scope: g, RelPath: "MEMORY.md"})
		assert(t, len(permSegs) == 3 && strings.Contains(permSegs[2], "proj-survives") && errors.Is(pErr, os.ErrPermission) && os.Chmod(gPath, 0o600) == nil, "perm degrade")
	}

	var barMu sync.Mutex
	barDir, entered, release, calls := ws1, make(chan struct{}), make(chan struct{}), 0
	barMod := newMod(t, knowledge.ModuleConfig{
		HomeDir: t.TempDir(),
		WorkspaceDir: func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
			barMu.Lock()
			calls++
			c, d := calls, barDir
			barMu.Unlock()
			if c == 1 {
				close(entered)
				<-release
			}
			return knowledge.WorkspaceDir{Dir: d, Bound: true, DirReady: true}, nil
		},
	})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = barMod.BuildContext(context.Background(), core.ContextHookInput{Session: store.Session{ID: "ses_bar"}})
	}()
	<-entered
	barMu.Lock()
	barDir = ws2
	barMu.Unlock()
	barMod.InvalidateSession("ses_bar")
	close(release)
	wg.Wait()
	assert(t, strings.Contains(buildL1(t, barMod, store.Session{ID: "ses_bar"})[0], "ws2-rules"), "stale BuildContext blocked")
	firstRes := make([][]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) { defer wg.Done(); firstRes[idx] = buildL1(t, barMod, store.Session{ID: "ses_first"}) }(i)
	}
	wg.Wait()
	assert(t, slices.Equal(firstRes[0], firstRes[1]), "concurrent first BuildContext consistent")
}

func TestModuleOption_CoreRuntimeIntegration(t *testing.T) {
	_, err := core.New(core.WithHome(t.TempDir()), knowledge.ModuleOption(nil))
	assert(t, errors.Is(err, knowledge.ErrInvalidConfig), "ModuleOption(nil)")
	home := t.TempDir()
	mod := newMod(t, knowledge.ModuleConfig{HomeDir: home})
	rt, err := core.New(core.WithHome(home), knowledge.ModuleOption(mod))
	assert(t, err == nil, "core.New: %v", err)
	defer func() { _ = rt.Close() }()
	assert(t, slices.Contains(rt.Capabilities().Modules, knowledge.CapabilityModule), "capability registered")

	// List.Lines and Read.Lines must match across empty, trailing-newline, and non-trailing-newline files.
	ctx := context.Background()
	for _, tc := range []struct {
		rel, content string
		wantLines    int
	}{
		{"empty.md", "", 0}, {"one.md", "a\n", 1}, {"two_notrail.md", "a\nb", 2}, {"two_trail.md", "a\nb\n", 2},
	} {
		mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: tc.rel, Content: tc.content})
		rd, err := mod.Memory().Read(ctx, knowledge.ReadMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: tc.rel})
		assert(t, err == nil && rd.Lines == tc.wantLines, "Read(%s).Lines=%d err=%v, want %d", tc.rel, rd.Lines, err, tc.wantLines)
	}
	listed, err := mod.Memory().List(ctx, knowledge.ListMemoryRequest{Scope: knowledge.ScopeGlobal})
	assert(t, err == nil && len(listed.Items) == 4, "List err=%v len=%d", err, len(listed.Items))
	for _, it := range listed.Items {
		rd, err := mod.Memory().Read(ctx, knowledge.ReadMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: it.RelPath})
		assert(t, err == nil && it.Lines == rd.Lines, "List(%s).Lines=%d != Read.Lines=%d", it.RelPath, it.Lines, rd.Lines)
	}

	// PeekLayer1Segments must never lock an uncached session while respecting an already-locked snapshot.
	w1 := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "PEEK_V1\n"})
	peek1, err := mod.PeekLayer1Segments(ctx, "ses_peek", "")
	assert(t, err == nil && strings.Contains(strings.Join(peek1, "\n"), "PEEK_V1"), "peek1=%v err=%v", peek1, err)
	w2 := mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "PEEK_V2\n", ExpectedVersion: w1.Version})
	locked := buildL1(t, mod, store.Session{ID: "ses_peek"})
	assert(t, strings.Contains(strings.Join(locked, "\n"), "PEEK_V2"), "unlocked session should observe V2 after peek: %v", locked)
	mustWriteMem(t, mod.Memory(), knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: "MEMORY.md", Content: "PEEK_V3\n", ExpectedVersion: w2.Version})
	peekLocked, err := mod.PeekLayer1Segments(ctx, "ses_peek", "")
	assert(t, err == nil && strings.Contains(strings.Join(peekLocked, "\n"), "PEEK_V2"), "peek on locked session must keep V2: %v err=%v", peekLocked, err)
}

func wsStatic(dir string) knowledge.WorkspaceDirResolver {
	return func(context.Context, string, string) (knowledge.WorkspaceDir, error) {
		return knowledge.WorkspaceDir{Dir: dir, Bound: true, DirReady: true}, nil
	}
}

func newMod(t *testing.T, cfg knowledge.ModuleConfig) *knowledge.Module {
	t.Helper()
	m, err := knowledge.NewModule(cfg)
	assert(t, err == nil, "%v", err)
	return m
}

func mustWriteMem(t *testing.T, st knowledge.MemoryStore, req knowledge.WriteMemoryRequest) knowledge.WriteMemoryResult {
	t.Helper()
	res, err := st.Write(context.Background(), req)
	assert(t, err == nil, "%v", err)
	return res
}

func buildL1(t *testing.T, mod *knowledge.Module, ses store.Session) []string {
	t.Helper()
	c, err := mod.BuildContext(context.Background(), core.ContextHookInput{Session: ses})
	assert(t, err == nil, "%v", err)
	return c.Layer1Segments
}

func assert(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func mustWriteFile(t *testing.T, filePath, content string) {
	t.Helper()
	assert(t, os.MkdirAll(filepath.Dir(filePath), 0o750) == nil && os.WriteFile(filePath, []byte(content), 0o600) == nil, "write %s", filePath)
}
