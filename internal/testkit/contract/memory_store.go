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
	if factory == nil {
		t.Fatal("MemoryStoreFactory must be non-nil")
	}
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
	require(t, errors.Is(st.Delete(ctx, knowledge.DeleteMemoryRequest{Scope: g, RelPath: "topics/style.md"}), knowledge.ErrInvalidInput), "Delete without version")
	require(t, errors.Is(st.Delete(ctx, knowledge.DeleteMemoryRequest{Scope: g, RelPath: "topics/style.md", ExpectedVersion: r1.Version}), knowledge.ErrVersionConflict), "Delete stale")
	require(t, st.Delete(ctx, knowledge.DeleteMemoryRequest{Scope: g, RelPath: "topics/style.md", ExpectedVersion: e1.Version}) == nil, "Delete matching")
	_, err = st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: "topics/style.md"})
	require(t, errors.Is(err, knowledge.ErrNotFound), "Read after Delete err = %v", err)
	after, err := st.List(ctx, knowledge.ListMemoryRequest{Scope: g})
	require(t, err == nil && len(after.Items) == 1 && after.Items[0].RelPath == "MEMORY.md", "List after Delete = (%+v, %v)", after, err)
}

func runMemoryPathContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, st := context.Background(), factory(t, MemoryStoreFactoryOptions{})
	for _, p := range []string{"", "notes.txt", ".hidden.md", ".git/config.md", "sub/.secret.md", "../escape.md", "a/../../escape.md", "/etc/passwd.md", "bad\x00.md", "bad\n.md", "dir/"} {
		_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: knowledge.ScopeGlobal, RelPath: p, Content: "x"})
		require(t, errors.Is(err, knowledge.ErrInvalidPath), "Write(%q) err = %v, want ErrInvalidPath", p, err)
	}
}

func runMemoryProjectIsolationContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, p := context.Background(), knowledge.ScopeProject
	st := factory(t, MemoryStoreFactoryOptions{SessionProjects: map[string]string{"ses_a": "prj_alpha", "ses_b": "prj_beta"}})
	_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, SessionID: "ses_unbound", RelPath: "MEMORY.md", Content: "x"})
	require(t, errors.Is(err, knowledge.ErrNoProject), "unbound session Write err = %v", err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, SessionID: "ses_a", ProjectID: "prj_beta", RelPath: "MEMORY.md", Content: "x"})
	require(t, errors.Is(err, knowledge.ErrInvalidInput), "forged ProjectID err = %v", err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: p, SessionID: "ses_a", RelPath: "MEMORY.md", Content: "alpha fact"})
	require(t, err == nil, "ses_a Write: %v", err)
	_, err = st.Read(ctx, knowledge.ReadMemoryRequest{Scope: p, SessionID: "ses_b", RelPath: "MEMORY.md"})
	require(t, errors.Is(err, knowledge.ErrNotFound), "ses_b Read alpha err = %v", err)
	got, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: p, ProjectID: "prj_alpha", RelPath: "MEMORY.md"})
	require(t, err == nil && got.Content == "alpha fact", "prj_alpha Read = (%+v, %v)", got, err)
}

func runMemoryOptimisticLockContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, st, g := context.Background(), factory(t, MemoryStoreFactoryOptions{}), knowledge.ScopeGlobal
	w1, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "alpha\nbeta\nalpha\n"})
	require(t, err == nil, "initial Write: %v", err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "dup", CreateOnly: true})
	require(t, errors.Is(err, knowledge.ErrAlreadyExists), "CreateOnly err = %v", err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "bad-opts.md", Content: "x", CreateOnly: true, ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
	require(t, errors.Is(err, knowledge.ErrInvalidInput), "CreateOnly+ExpectedVersion err = %v", err)
	var vce, draftErr *knowledge.VersionConflictError
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "no-ver"})
	require(t, errors.As(err, &vce) && vce.CurrentVersion == w1.Version && vce.CurrentContent == "alpha\nbeta\nalpha\n" && vce.ConflictDraftPath == "", "overwrite without version err = %v", err)
	_, err = st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "notes.md", Content: "human draft", ExpectedVersion: "sha256:stale", SaveConflictDraft: true})
	require(t, errors.As(err, &draftErr) && strings.HasPrefix(draftErr.ConflictDraftPath, "notes.conflict-") && strings.HasSuffix(draftErr.ConflictDraftPath, ".md"), "SaveConflictDraft err = %v", err)
	draft, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: draftErr.ConflictDraftPath})
	require(t, err == nil && draft.Content == "human draft", "Read draft = (%+v, %v)", draft, err)
	_, err = st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "alpha", NewText: "gamma"})
	require(t, errors.Is(err, knowledge.ErrEditTargetAmbiguous), "ambiguous Edit err = %v", err)
	_, err = st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "missing", NewText: "gamma"})
	require(t, errors.Is(err, knowledge.ErrEditTargetNotFound), "missing Edit err = %v", err)
	eAll, err := st.Edit(ctx, knowledge.EditMemoryRequest{Scope: g, RelPath: "notes.md", OldText: "alpha", NewText: "gamma", ReplaceAll: true})
	require(t, err == nil && eAll.Replacements == 2, "ReplaceAll Edit = (%+v, %v)", eAll, err)
}

func runMemorySecretContract(t *testing.T, factory MemoryStoreFactory) {
	ctx, g, known := context.Background(), knowledge.ScopeGlobal, "eri-custom-provider-key-9876543210"
	st := factory(t, MemoryStoreFactoryOptions{KnownSecrets: []string{known + "\n", "${OPENAI_API_KEY}", "ollama"}})
	for _, tc := range []struct{ name, payload string }{
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA"}, {"sk_proj", "token=sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz"},
		{"ghp", "ghp_1234567890abcdefghij1234567890abcd"}, {"github_pat", "github_pat_1234567890_abcdefghij1234567890"},
		{"google", "AIzaSyD-1234567890abcdefGHIJKLMNOPQRS"}, {"aws", "AKIAIOSFODNN7EXAMPLE"},
		{"slack", "xoxb-1234567890-abcdefghij"}, {"bearer", "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"},
		{"url_creds", "https://alice:supersecret@db.internal.example/app"}, {"known_literal", "my key is " + known},
	} {
		var se *knowledge.SecretDetectedError
		_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: tc.name + ".md", Content: tc.payload})
		require(t, errors.As(err, &se) && errors.Is(err, knowledge.ErrSecretDetected) && se.Rule != "" && !strings.Contains(err.Error(), tc.payload) && !strings.Contains(err.Error(), known), "Write(%s) err = %v", tc.name, err)
	}
	_, err := st.Write(ctx, knowledge.WriteMemoryRequest{Scope: g, RelPath: "env.md", Content: "Export OPENAI_API_KEY=${OPENAI_API_KEY} and local ollama note.\n"})
	require(t, err == nil, "benign env/local doc rejected: %v", err)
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
	require(t, wins.Load() == 1 && conflicts.Load() == workers-1, "wins=%d conflicts=%d", wins.Load(), conflicts.Load())
	final, err := st.Read(ctx, knowledge.ReadMemoryRequest{Scope: g, RelPath: "race.md"})
	require(t, err == nil && final.Content == winnerVal.Load().(string), "final Read = (%+v, %v)", final, err)
}

func require(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
