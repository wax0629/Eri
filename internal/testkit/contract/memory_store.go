package contract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wax0629/eri/pkg/modules/knowledge"
)

// MemoryStoreFactoryOptions injects session-to-project mappings and known secrets into a test MemoryStore.
type MemoryStoreFactoryOptions struct {
	SessionProjects map[string]string
	KnownSecrets    []string
}

// MemoryStoreFactory constructs an isolated knowledge.MemoryStore for one contract subtest.
type MemoryStoreFactory func(t *testing.T, opts MemoryStoreFactoryOptions) knowledge.MemoryStore

// RunMemoryStoreContract executes the shared behavioral contract suite against factory.
func RunMemoryStoreContract(t *testing.T, factory MemoryStoreFactory) {
	t.Helper()
	require(t, factory != nil, "MemoryStoreFactory must be non-nil")
	t.Run("crud_and_list", func(t *testing.T) { runMemoryCRUDContract(t, factory) })
	t.Run("path_validation", func(t *testing.T) { runMemoryPathContract(t, factory) })
	t.Run("project_isolation", func(t *testing.T) { runMemoryProjectIsolationContract(t, factory) })
	t.Run("optimistic_lock_and_drafts", func(t *testing.T) { runMemoryOptimisticLockContract(t, factory) })
	t.Run("secret_guard", func(t *testing.T) { runMemorySecretContract(t, factory) })
	t.Run("concurrent_writers", func(t *testing.T) { runMemoryConcurrencyContract(t, factory) })
}

func runMemoryCRUDContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, st, g := context.Background(), factory(t, MemoryStoreFactoryOptions{}), knowledge.ScopeGlobal
	empty, err := st.List(ctx, knowledge.ListMemoryRequest{Scope: g})
	require(t, err == nil && len(empty.Items) == 0, "empty List = (%+v, %v)", empty, err)
	_, err = st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: "MEMORY.md"})
	require(t, errors.Is(err, knowledge.ErrNotFound), "missing Read err = %v", err)
	w1, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "topics/style.md", Content: "# Style\nUse concise names.\n"})
	require(t, err == nil && w1.Created && strings.HasPrefix(w1.Version, "sha256:"), "create Write = (%+v, %v)", w1, err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "MEMORY.md", Content: "- Prefer stdlib\n"})
	require(t, err == nil, "create MEMORY.md: %v", err)
	listed, err := st.List(ctx, knowledge.ListMemoryRequest{Scope: g})
	require(t, err == nil && len(listed.Items) == 2 && listed.Items[0].RelPath == "MEMORY.md" && listed.Items[1].RelPath == "topics/style.md", "List = (%+v, %v)", listed, err)
	r1, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: "topics/style.md"})
	require(t, err == nil && r1.Content == "# Style\nUse concise names.\n" && r1.Version == w1.Version, "Read = (%+v, %v)", r1, err)
	e1, err := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "topics/style.md", OldText: "concise", NewText: "clear", ExpectedVersion: r1.Version})
	require(t, err == nil && e1.Replacements == 1 && e1.Version != r1.Version, "Edit = (%+v, %v)", e1, err)
	require(t, errors.Is(st.Delete(ctx, knowledge.DeleteMemoryRequest{Scope: g, RelPath: "topics/style.md"}), knowledge.ErrInvalidInput), "Delete no version")
	require(t, errors.Is(st.Delete(ctx, knowledge.DeleteMemoryRequest{Scope: g, RelPath: "topics/style.md", ExpectedVersion: r1.Version}), knowledge.ErrVersionConflict), "Delete stale")
	require(t, st.Delete(ctx, knowledge.DeleteMemoryRequest{Scope: g, RelPath: "topics/style.md", ExpectedVersion: e1.Version}) == nil, "Delete matching")
	_, err = st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: "topics/style.md"})
	after, lErr := st.List(ctx, knowledge.ListMemoryRequest{Scope: g})
	require(t, errors.Is(err, knowledge.ErrNotFound) && lErr == nil && len(after.Items) == 1 && after.Items[0].RelPath == "MEMORY.md", "post-Delete")
}

func runMemoryPathContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, st := context.Background(), factory(t, MemoryStoreFactoryOptions{})
	for _, p := range []string{"", "notes.txt", ".hidden.md", ".git/config.md", "sub/.secret.md", "../escape.md", "a/../../escape.md", "/etc/passwd.md", "bad\x00.md", "bad\n.md", "dir/", "topic#1.md", "test?.md", "a:b.md"} {
		_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: p, Content: "x"})
		require(t, errors.Is(err, knowledge.ErrInvalidPath), "Write(%q) err = %v", p, err)
	}
}

func runMemoryProjectIsolationContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, p := context.Background(), knowledge.ScopeProject
	st := factory(t, MemoryStoreFactoryOptions{SessionProjects: map[string]string{"ses_a": "prj_alpha", "ses_b": "prj_beta"}})
	_, e1 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, SessionID: "ses_unbound", RelPath: "MEMORY.md", Content: "x"})
	_, e2 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, SessionID: "ses_a", ProjectID: "prj_beta", RelPath: "MEMORY.md", Content: "x"})
	require(t, errors.Is(e1, knowledge.ErrNoProject) && errors.Is(e2, knowledge.ErrInvalidInput), "isolation guards=(%v,%v)", e1, e2)
	_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, SessionID: "ses_a", RelPath: "MEMORY.md", Content: "alpha fact"})
	require(t, err == nil, "ses_a Write: %v", err)
	_, e3 := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: p, SessionID: "ses_b", RelPath: "MEMORY.md"})
	got, rErr := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: p, ProjectID: "prj_alpha", RelPath: "MEMORY.md"})
	require(t, errors.Is(e3, knowledge.ErrNotFound) && rErr == nil && got.Content == "alpha fact", "project isolation")
}

func runMemoryOptimisticLockContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, st, g := context.Background(), factory(t, MemoryStoreFactoryOptions{}), knowledge.ScopeGlobal
	w1, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "alpha\nbeta\nalpha\n"})
	require(t, err == nil, "initial Write: %v", err)
	_, e1 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "dup", CreateOnly: true})
	_, e2 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "bad-opts.md", Content: "x", CreateOnly: true, ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
	require(t, errors.Is(e1, knowledge.ErrAlreadyExists) && errors.Is(e2, knowledge.ErrInvalidInput), "CreateOnly errs=(%v,%v)", e1, e2)
	var vce, draftErr *knowledge.VersionConflictError
	_, e3 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "no-ver"})
	_, e4 := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "human draft", ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
	require(t, errors.As(e3, &vce) && vce.CurrentVersion == w1.Version && vce.CurrentContent == "alpha\nbeta\nalpha\n" && vce.ConflictDraftPath == "", "no-ver conflict")
	require(t, errors.As(e4, &draftErr) && strings.HasPrefix(draftErr.ConflictDraftPath, "notes.conflict-") && strings.HasSuffix(draftErr.ConflictDraftPath, ".md"), "draft conflict")
	draft, dErr := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: draftErr.ConflictDraftPath})
	require(t, dErr == nil && draft.Content == "human draft", "read draft")
	_, e5 := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "alpha", NewText: "gamma"})
	_, e6 := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "missing", NewText: "gamma"})
	_, e7 := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "alpha", NewText: "gamma", ReplaceAll: true})
	_, e8 := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "alpha", NewText: "gamma", ReplaceAll: true, ExpectedVersion: "sha256:stale"})
	require(t, errors.Is(e5, knowledge.ErrEditTargetAmbiguous) && errors.Is(e6, knowledge.ErrEditTargetNotFound) && errors.Is(e7, knowledge.ErrInvalidInput) && errors.Is(e8, knowledge.ErrVersionConflict), "Edit errs")
	eAll, aErr := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "alpha", NewText: "gamma", ReplaceAll: true, ExpectedVersion: w1.Version})
	require(t, aErr == nil && eAll.Replacements == 2, "ReplaceAll")
}

func runMemorySecretContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, g, known, shortKey := context.Background(), knowledge.ScopeGlobal, "eri-custom-provider-key-9876543210", "k9x4m2"
	st := factory(t, MemoryStoreFactoryOptions{KnownSecrets: []string{known + "\n", shortKey, "${OPENAI_API_KEY}"}})
	for _, tc := range [][2]string{
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA"}, {"sk_proj", "token=sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz"},
		{"ghp", "ghp_1234567890abcdefghij1234567890abcd"}, {"github_pat", "github_pat_1234567890_abcdefghij1234567890"},
		{"google", "AIzaSyD-1234567890abcdefGHIJKLMNOPQRS"}, {"aws", "AKIAIOSFODNN7EXAMPLE"},
		{"slack", "xoxb-1234567890-abcdefghij"}, {"bearer", "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"},
		{"url_creds", "https://alice:supersecret@db.internal.example/app"}, {"known_literal", "my key is " + known}, {"known_short", "tok=" + shortKey},
	} {
		var se *knowledge.SecretDetectedError
		_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: tc[0] + ".md", Content: tc[1], ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
		require(t, errors.As(err, &se) && errors.Is(err, knowledge.ErrSecretDetected) && se.Rule != "" && !strings.Contains(err.Error(), tc[1]) && !strings.Contains(err.Error(), known) && !strings.Contains(err.Error(), shortKey), "Write(%s) err = %v", tc[0], err)
	}
	_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "env.md", Content: "Export OPENAI_API_KEY=${OPENAI_API_KEY}\n"})
	require(t, err == nil, "benign env doc: %v", err)
	_, err = st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "env.md", OldText: "${OPENAI_API_KEY}", NewText: known})
	require(t, errors.Is(err, knowledge.ErrSecretDetected), "Edit known secret err = %v", err)
}

func runMemoryConcurrencyContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, st, g := context.Background(), factory(t, MemoryStoreFactoryOptions{}), knowledge.ScopeGlobal
	seed, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "race.md", Content: "initial\n"})
	require(t, err == nil, "seed: %v", err)
	const workers = 12
	var wg sync.WaitGroup
	var wins, conflicts atomic.Int32
	var winnerVal atomic.Value
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			body := fmt.Sprintf("winner-%d\n", id)
			switch _, wErr := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "race.md", Content: body, ExpectedVersion: seed.Version}); {
			case wErr == nil:
				wins.Add(1)
				winnerVal.Store(body)
			case errors.Is(wErr, knowledge.ErrVersionConflict):
				conflicts.Add(1)
			default:
				t.Errorf("worker %d err: %v", id, wErr)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	final, rErr := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: "race.md"})
	require(t, rErr == nil && wins.Load() == 1 && conflicts.Load() == workers-1 && final.Content == winnerVal.Load().(string), "wins=%d conflicts=%d", wins.Load(), conflicts.Load())
}

func require(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
