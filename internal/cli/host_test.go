package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
	"github.com/wax0629/eri/pkg/tools"
)

func TestNewHostRuntimeWiringAndInvariant5Layer1Stability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := filepath.Join(t.TempDir(), "host-home")
	host, err := NewHostRuntime(home)
	if err != nil {
		t.Fatalf("NewHostRuntime: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})

	// Shared *store.Store contract between core.Runtime and workspace.Manager.
	if host.Store == nil || host.Runtime.Store() != host.Store {
		t.Fatalf("host.Runtime.Store() must be the exact same *store.Store instance as host.Store")
	}

	// Capabilities must include both core and pkg/modules/workspace.
	caps := host.Runtime.Capabilities()
	if !slices.Contains(caps.Modules, "core") || !slices.Contains(caps.Modules, workspace.CapabilityModule) {
		t.Fatalf("Runtime.Capabilities().Modules = %v, want core and %s", caps.Modules, workspace.CapabilityModule)
	}

	// Standard read/write/edit tools registered in lexicographical order (Layer 1 prefix stability).
	wantTools := []string{tools.ToolNameEdit, tools.ToolNameRead, tools.ToolNameWrite}
	if got := host.Runtime.Tools().Names(); !slices.Equal(got, wantTools) {
		t.Fatalf("registered tools = %v, want %v", got, wantTools)
	}

	// Invariant #5 (§3.2 #5): Layer 1 System prompt and sorted tool definitions stay byte-identical
	// across consecutive steps and independent runtime constructions.
	sess, err := host.Store.CreateSession(ctx, store.Session{Title: "layer1-check", ActiveModel: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := host.Store.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	spec := testkit.ModelCfg("m1").ToSpec("mock", testkit.ProviderCfg("Mock", model.WireAPIOpenAICompletions, "https://mock.local/v1", testkit.ModelCfg("m1")))

	cb, err := core.NewContextBuilder(core.ContextBuilderConfig{
		Store:        host.Store,
		Tools:        host.Runtime.Tools(),
		SystemPrompt: DefaultLayer1SystemPrompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	req1, err := cb.Build(ctx, core.BuildRequestInput{Session: sess, Run: run, StepNo: 1, ModelSpec: spec})
	if err != nil {
		t.Fatal(err)
	}
	req2, err := cb.Build(ctx, core.BuildRequestInput{Session: sess, Run: run, StepNo: 2, ModelSpec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if req1.System != DefaultLayer1SystemPrompt || req1.System != req2.System {
		t.Fatalf("Layer 1 system prompt drifted or mismatched: len1=%d len2=%d", len(req1.System), len(req2.System))
	}
	if !strings.Contains(req1.System, "Eri") || !strings.Contains(req1.System, "read") || !strings.Contains(req1.System, "write") || !strings.Contains(req1.System, "edit") {
		t.Fatalf("DefaultLayer1SystemPrompt missing core instructions: %q", req1.System)
	}
	tools1, _ := json.Marshal(req1.Tools)
	tools2, _ := json.Marshal(req2.Tools)
	if !bytes.Equal(tools1, tools2) {
		t.Fatalf("Layer 1 tool definitions drifted across steps")
	}

	// Verify blob://<action_id> read via standard read tool hits <home>/blobs/<action_id>.txt.
	blobsDir := filepath.Join(home, "blobs")
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobsDir, "act_host_blob.txt"), []byte("blob-line-1\nblob-line-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	readTool, ok := host.Runtime.Tools().Get(tools.ToolNameRead)
	if !ok {
		t.Fatal("read tool not registered")
	}
	res, err := readTool.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameRead,
		SessionID: sess.ID,
		Input:     json.RawMessage(`{"path":"blob://act_host_blob","offset":1,"limit":1}`),
	})
	if err != nil || res.IsError || !strings.Contains(res.Output, "blob-line-1") || res.Metadata["next_offset"] != "2" {
		t.Fatalf("blob read result = (%+v, %v)", res, err)
	}
}

func TestWorkspaceToolsAdapterReadWriteEditAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil adapter returns tools.ErrCapabilityUnavailable without panicking.
	nilAdapter := newWorkspaceToolsAdapter(nil)
	if _, err := nilAdapter.ReadFile(ctx, tools.ReadFileRequest{Path: "a.txt"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil ReadFile err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.WriteFile(ctx, tools.WriteFileRequest{Path: "a.txt"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil WriteFile err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.EditFile(ctx, tools.EditFileRequest{Path: "a.txt"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil EditFile err = %v, want ErrCapabilityUnavailable", err)
	}

	home := filepath.Join(t.TempDir(), "adapter-home")
	host, err := NewHostRuntime(home)
	if err != nil {
		t.Fatalf("NewHostRuntime: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })

	proj, err := host.Store.CreateProject(ctx, store.Project{Name: "AdapterProj"})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := host.Store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "AdapterSess"})
	if err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()
	if _, err := host.Workspace.BindProjectDir(ctx, proj.ID, wsDir, workspace.WithTrusted(true)); err != nil {
		t.Fatal(err)
	}

	adapter := newWorkspaceToolsAdapter(host.Workspace)

	// 1. Write new file -> Created=true, TotalLines, EditDiffRef, DiffSummary populated.
	wRes, err := adapter.WriteFile(ctx, tools.WriteFileRequest{
		SessionID:  sess.ID,
		Path:       "notes.txt",
		Content:    "alpha\nbeta\ngamma\n",
		CreateOnly: true,
	})
	if err != nil {
		t.Fatalf("WriteFile create: %v", err)
	}
	if !wRes.Created || wRes.TotalLines != 3 || wRes.EditDiffRef == "" || wRes.DiffSummary != "+3/-0 lines" {
		t.Fatalf("WriteFile create result = %+v", wRes)
	}

	// 2. CreateOnly on existing file maps workspace.ErrVersionConflict -> tools.ErrAlreadyExists.
	if _, err := adapter.WriteFile(ctx, tools.WriteFileRequest{
		SessionID:  sess.ID,
		Path:       "notes.txt",
		Content:    "dup",
		CreateOnly: true,
	}); !errors.Is(err, tools.ErrAlreadyExists) {
		t.Fatalf("WriteFile CreateOnly duplicate err = %v, want tools.ErrAlreadyExists", err)
	}

	// 3. Stale ExpectedVersion on WriteFile maps to *tools.VersionConflictError with CurrentVersion.
	if _, err := adapter.WriteFile(ctx, tools.WriteFileRequest{
		SessionID:       sess.ID,
		Path:            "notes.txt",
		Content:         "overwrite",
		ExpectedVersion: "sha256:stale",
	}); !errors.Is(err, tools.ErrVersionConflict) {
		t.Fatalf("WriteFile stale version err = %v, want tools.ErrVersionConflict", err)
	} else {
		var vcErr *tools.VersionConflictError
		if !errors.As(err, &vcErr) || vcErr.CurrentVersion != wRes.Version || vcErr.Missing {
			t.Fatalf("WriteFile VersionConflictError = %+v, want CurrentVersion=%q Missing=false", vcErr, wRes.Version)
		}
	}
	// Writing with ExpectedVersion after file deletion sets Missing=true on VersionConflictError.
	if _, err := adapter.WriteFile(ctx, tools.WriteFileRequest{
		SessionID:       sess.ID,
		Path:            "deleted.txt",
		Content:         "recreate",
		ExpectedVersion: "sha256:old",
	}); !errors.Is(err, tools.ErrVersionConflict) {
		t.Fatalf("WriteFile missing expected_version err = %v, want tools.ErrVersionConflict", err)
	} else {
		var vcErr *tools.VersionConflictError
		if !errors.As(err, &vcErr) || !vcErr.Missing || vcErr.CurrentVersion != "" {
			t.Fatalf("WriteFile missing VersionConflictError = %+v, want Missing=true CurrentVersion=\"\"", vcErr)
		}
	}

	// 4. ReadFile pagination, beyond EOF normalization, missing file, and binary file.
	r1, err := adapter.ReadFile(ctx, tools.ReadFileRequest{SessionID: sess.ID, Path: "notes.txt", Offset: 1, Limit: 2})
	if err != nil || r1.StartLine != 1 || r1.EndLine != 2 || r1.TotalLines != 3 || !r1.Truncated || r1.NextOffset != 3 || r1.Version != wRes.Version {
		t.Fatalf("ReadFile page 1 = (%+v, %v)", r1, err)
	}
	rBeyond, err := adapter.ReadFile(ctx, tools.ReadFileRequest{SessionID: sess.ID, Path: "notes.txt", Offset: 50, Limit: 10})
	if err != nil || rBeyond.StartLine != 0 || rBeyond.EndLine != 0 || rBeyond.NextOffset != 0 || rBeyond.TotalLines != 3 {
		t.Fatalf("ReadFile beyond EOF = (%+v, %v)", rBeyond, err)
	}
	if _, err := adapter.ReadFile(ctx, tools.ReadFileRequest{SessionID: sess.ID, Path: "missing.txt"}); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("ReadFile missing err = %v, want tools.ErrNotFound", err)
	}

	// 5. EditFile: exact match, not found, ambiguous, version conflict, missing file, binary file.
	eRes, err := adapter.EditFile(ctx, tools.EditFileRequest{
		SessionID:       sess.ID,
		Path:            "notes.txt",
		OldText:         "beta",
		NewText:         "BETA",
		ExpectedVersion: r1.Version,
	})
	if err != nil || eRes.Replacements != 1 || eRes.EditDiffRef == "" || eRes.Diff == "" || eRes.DiffSummary != "+1/-1 lines" {
		t.Fatalf("EditFile result = (%+v, %v)", eRes, err)
	}
	if _, err := adapter.EditFile(ctx, tools.EditFileRequest{
		SessionID:       sess.ID,
		Path:            "notes.txt",
		OldText:         "BETA",
		NewText:         "beta2",
		ExpectedVersion: r1.Version, // stale!
	}); !errors.Is(err, tools.ErrVersionConflict) {
		t.Fatalf("EditFile stale version err = %v, want tools.ErrVersionConflict", err)
	} else {
		var vcErr *tools.VersionConflictError
		if !errors.As(err, &vcErr) || vcErr.CurrentVersion != eRes.Version || vcErr.Missing {
			t.Fatalf("EditFile VersionConflictError = %+v, want CurrentVersion=%q Missing=false", vcErr, eRes.Version)
		}
	}
	if _, err := adapter.EditFile(ctx, tools.EditFileRequest{
		SessionID: sess.ID,
		Path:      "notes.txt",
		OldText:   "does-not-exist",
		NewText:   "x",
	}); !errors.Is(err, tools.ErrEditMatchNotFound) {
		t.Fatalf("EditFile missing match err = %v, want tools.ErrEditMatchNotFound", err)
	}
	if _, err := adapter.WriteFile(ctx, tools.WriteFileRequest{SessionID: sess.ID, Path: "dup.txt", Content: "foo\nfoo\n"}); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.EditFile(ctx, tools.EditFileRequest{
		SessionID: sess.ID,
		Path:      "dup.txt",
		OldText:   "foo",
		NewText:   "bar",
	}); !errors.Is(err, tools.ErrEditAmbiguousMatch) {
		t.Fatalf("EditFile ambiguous err = %v, want tools.ErrEditAmbiguousMatch", err)
	}
	if _, err := adapter.EditFile(ctx, tools.EditFileRequest{
		SessionID: sess.ID,
		Path:      "nope.txt",
		OldText:   "a",
		NewText:   "b",
	}); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("EditFile missing file err = %v, want tools.ErrNotFound", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.EditFile(ctx, tools.EditFileRequest{
		SessionID: sess.ID,
		Path:      "bin.dat",
		OldText:   "a",
		NewText:   "b",
	}); !errors.Is(err, tools.ErrBinaryFile) {
		t.Fatalf("EditFile binary err = %v, want tools.ErrBinaryFile", err)
	}
	if countContentLines("") != 0 || countContentLines("a") != 1 || countContentLines("a\n") != 1 || countContentLines("a\nb") != 2 {
		t.Fatalf("countContentLines edge cases failed")
	}
}

func TestHostRuntimeLifecycleAndShutdownDrainOrder(t *testing.T) {
	t.Parallel()

	// 1. Mid-init error (failing core.Option) closes host-opened store cleanly without leaking.
	badHome := filepath.Join(t.TempDir(), "bad-init")
	if _, err := NewHostRuntime(badHome, core.WithMaxSteps(0)); err == nil {
		t.Fatal("NewHostRuntime(WithMaxSteps(0)) expected error, got nil")
	}
	// Opening state.db again proves it was not left corrupted/locked.
	stCheck, err := store.Open(filepath.Join(badHome, "state.db"))
	if err != nil {
		t.Fatalf("reopen store after failed NewHostRuntime: %v", err)
	}
	_ = stCheck.Close()

	// 2. Timeout during shutdownHostRuntime keeps BOTH host-owned Store open and SchedulerLock held
	// until background Runtime.Shutdown drains, then closes Store BEFORE releasing SchedulerLock.
	home := filepath.Join(t.TempDir(), "drain-home")
	lock, err := core.AcquireSchedulerLock(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })

	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	host, err := NewHostRuntime(home,
		core.WithSchedulerLock(lock),
		core.WithSubprocessReaper(func(ctx context.Context) error {
			select {
			case <-blocked:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewHostRuntime: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = host.Close()
	})
	if err := host.Runtime.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- shutdownHostRuntime(host, lock, 25*time.Millisecond) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdownHostRuntime = %v, want DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdownHostRuntime blocked past timeout")
	}

	// While reaper is still running, store must NOT be prematurely closed and lock must stay held.
	if host.Store.DB() == nil {
		t.Fatal("host-owned store closed prematurely before Runtime.Shutdown drained")
	}
	if second, err := core.AcquireSchedulerLock(home); !errors.Is(err, core.ErrSchedulerLocked) {
		_ = second.Release()
		t.Fatalf("scheduler lock released before store closed: %v", err)
	}

	release()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		second, err := core.AcquireSchedulerLock(home)
		if err == nil {
			defer func() { _ = second.Release() }()
			if host.Store.DB() != nil {
				t.Fatal("scheduler lock released before host-owned store closed")
			}
			return
		}
		if !errors.Is(err, core.ErrSchedulerLocked) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scheduler lock still held after host shutdown drained")
}

func TestServeAndStandaloneRunShareHostWiring(t *testing.T) {
	t.Parallel()

	t.Run("eri serve exposes workspace capability, HTTP workspace API, and Layer 1 prompt", func(t *testing.T) {
		t.Parallel()

		var (
			mu          sync.Mutex
			seenSystem  string
			seenToolSet []string
		)
		mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
				Tools []struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tools"`
			}
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			for _, m := range req.Messages {
				if m.Role == "system" {
					seenSystem = m.Content
				}
			}
			seenToolSet = nil
			for _, td := range req.Tools {
				seenToolSet = append(seenToolSet, td.Function.Name)
			}
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"wired-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer mockLLM.Close()

		home := filepath.Join(t.TempDir(), "serve-host-home")
		reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.UpsertProvider("mock", testkit.ProviderCfg("Mock", model.WireAPIOpenAICompletions, mockLLM.URL+"/v1", testkit.ModelCfg("m1"))); err != nil {
			t.Fatal(err)
		}
		auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := auth.SetCredential("mock", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "sk-host-test"}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var stdout, stderr bytes.Buffer
		doneCh := make(chan int, 1)
		go func() {
			doneCh <- Run(ctx, []string{"serve", "--home", home, "--addr", "127.0.0.1:0"}, &stdout, &stderr)
		}()

		var ep core.ServerEndpoint
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			var err error
			ep, err = core.ReadServerEndpoint(home)
			if err == nil && ep.Addr != "" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if ep.Addr == "" {
			cancel()
			<-doneCh
			t.Fatalf("serve failed to publish server.json (stderr=%q)", stderr.String())
		}

		baseURL := "http://" + ep.Addr
		httpClient := &http.Client{Timeout: 3 * time.Second}

		// 1. Capabilities contains pkg/modules/workspace.
		resp, err := httpClient.Get(baseURL + "/api/capabilities")
		if err != nil {
			cancel()
			<-doneCh
			t.Fatal(err)
		}
		var caps struct {
			Modules []string `json:"modules"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&caps)
		_ = resp.Body.Close()
		if !slices.Contains(caps.Modules, workspace.CapabilityModule) {
			cancel()
			<-doneCh
			t.Fatalf("GET /api/capabilities modules = %v, want %s", caps.Modules, workspace.CapabilityModule)
		}

		// 2. Create project, bind & trust workspace dir, read file over HTTP.
		wsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("hi-eri\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		postJSON := func(method, urlStr string, payload any) []byte {
			raw, _ := json.Marshal(payload)
			req, _ := http.NewRequestWithContext(context.Background(), method, urlStr, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			r, err := httpClient.Do(req)
			if err != nil {
				cancel()
				<-doneCh
				t.Fatalf("%s %s: %v", method, urlStr, err)
			}
			defer func() { _ = r.Body.Close() }()
			b, _ := io.ReadAll(r.Body)
			if r.StatusCode >= 300 {
				cancel()
				<-doneCh
				t.Fatalf("%s %s status=%d body=%s", method, urlStr, r.StatusCode, string(b))
			}
			return b
		}
		var proj struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(postJSON(http.MethodPost, baseURL+"/api/projects", map[string]any{"name": "ServeWS"}), &proj)
		postJSON(http.MethodPut, baseURL+"/api/projects/"+proj.ID+"/workspace", map[string]any{"root_path": wsDir, "trusted": true})

		fcResp, err := httpClient.Get(baseURL + "/api/projects/" + proj.ID + "/files/content?path=hello.txt")
		if err != nil {
			cancel()
			<-doneCh
			t.Fatal(err)
		}
		var fc struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(fcResp.Body).Decode(&fc)
		_ = fcResp.Body.Close()
		if fc.Content != "hi-eri\n" {
			cancel()
			<-doneCh
			t.Fatalf("files/content = %q, want %q", fc.Content, "hi-eri\n")
		}

		// 3. Run a turn via eri run -> server mode and confirm DefaultLayer1SystemPrompt + standard tools reached LLM.
		var runOut, runErr bytes.Buffer
		if code := Run(context.Background(), []string{"run", "--home", home, "--project", proj.ID, "--model", "mock/m1", "say hi"}, &runOut, &runErr); code != 0 {
			cancel()
			<-doneCh
			t.Fatalf("eri run via serve failed: code=%d stderr=%q", code, runErr.String())
		}
		mu.Lock()
		gotSys := seenSystem
		gotTools := slices.Clone(seenToolSet)
		mu.Unlock()
		if gotSys != DefaultLayer1SystemPrompt {
			cancel()
			<-doneCh
			t.Fatalf("serve system prompt = %q, want DefaultLayer1SystemPrompt", gotSys)
		}
		if !slices.Equal(gotTools, []string{"edit", "read", "write"}) {
			cancel()
			<-doneCh
			t.Fatalf("serve tools = %v, want [edit read write]", gotTools)
		}

		cancel()
		if code := <-doneCh; code != 0 {
			t.Fatalf("serve shutdown code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	})

	t.Run("standalone eri run wires Layer 1 prompt, standard tools, scratch dir, and unfenced absolute paths", func(t *testing.T) {
		t.Parallel()

		home := filepath.Join(t.TempDir(), "standalone-host-home")
		outsideFile := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outsideFile, []byte("from-outside\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.UpsertProvider("mock", testkit.ProviderCfg("Mock", model.WireAPIOpenAICompletions, "http://127.0.0.1:0/v1", testkit.ModelCfg("m1"))); err != nil {
			t.Fatal(err)
		}

		var (
			mu           sync.Mutex
			turn         int
			seenSystem   string
			seenTools    []string
			sawScratchOK bool
			sawOutsideOK bool
		)
		writeArgs, _ := json.Marshal(map[string]any{"path": "draft.txt", "content": "scratch-ok\n"})
		readAbsArgs, _ := json.Marshal(map[string]any{"path": outsideFile})
		prov := &cliScriptedProvider{
			streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
				mu.Lock()
				turn++
				curTurn := turn
				seenSystem = req.System
				seenTools = nil
				for _, td := range req.Tools {
					seenTools = append(seenTools, td.Name)
				}
				for _, m := range req.Messages {
					for _, b := range m.Content {
						if b.Type == model.BlockTypeToolResult && !b.IsError {
							if b.ToolUseID == "tu_ws_1" && strings.Contains(b.ToolOutput, "draft.txt") {
								sawScratchOK = true
							}
							if b.ToolUseID == "tu_ws_2" && strings.Contains(b.ToolOutput, "from-outside") {
								sawOutsideOK = true
							}
						}
					}
				}
				mu.Unlock()

				ch := make(chan model.StreamEvent, 8)
				if curTurn == 1 {
					ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_ws_1", ToolName: "write"}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_ws_1", ToolName: "write", ToolInput: writeArgs}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tu_ws_2", ToolName: "read"}
					ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tu_ws_2", ToolName: "read", ToolInput: readAbsArgs}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				} else {
					ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "standalone-pi-aligned-ok"}
					ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
				}
				close(ch)
				return ch, nil
			},
		}

		var stdout, stderr bytes.Buffer
		code := runRunWithCoreOptions(
			context.Background(),
			[]string{"--home", home, "--model", "mock/m1", "write draft and read outside"},
			nil,
			&stdout,
			&stderr,
			core.WithProvider("mock", prov),
			core.WithPollInterval(15*time.Millisecond),
		)
		if code != 0 {
			t.Fatalf("standalone eri run failed: code=%d stderr=%q", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "standalone-pi-aligned-ok" {
			t.Fatalf("stdout = %q, want standalone-pi-aligned-ok", stdout.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if seenSystem != DefaultLayer1SystemPrompt {
			t.Fatalf("standalone system prompt = %q, want DefaultLayer1SystemPrompt", seenSystem)
		}
		if !slices.Equal(seenTools, []string{"edit", "read", "write"}) {
			t.Fatalf("standalone tools = %v, want [edit read write]", seenTools)
		}
		if !sawScratchOK {
			t.Fatal("expected relative write in unbound standalone session to succeed in scratch dir")
		}
		if !sawOutsideOK {
			t.Fatal("expected absolute read outside scratch dir to succeed (#148)")
		}
		matches, err := filepath.Glob(filepath.Join(home, "scratch", "*", "draft.txt"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("scratch draft.txt glob = (%v, %v), want 1 file under <home>/scratch/<session_id>/", matches, err)
		}
	})

	t.Run("host built-in read/write/edit tools encode via Gemini parametersJsonSchema", func(t *testing.T) {
		t.Parallel()

		var (
			mu          sync.Mutex
			capturedRaw []byte
		)
		mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			capturedRaw = append([]byte(nil), raw...)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"gemini-4-ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
		}))
		defer mockGemini.Close()

		home := filepath.Join(t.TempDir(), "gemini-host-home")
		reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.UpsertProvider("google", testkit.ProviderCfg("Google", model.WireAPIGoogleGemini, mockGemini.URL+"/v1beta", testkit.ModelCfg("gemini-4-neon"))); err != nil {
			t.Fatal(err)
		}
		auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := auth.SetCredential("google", model.AuthCredential{Type: model.AuthTypeAPIKey, Key: "AIzaTestKey1234567890"}); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code := runRunWithCoreOptions(
			context.Background(),
			[]string{"--home", home, "--model", "google/gemini-4-neon", "ping"},
			nil,
			&stdout,
			&stderr,
			core.WithPollInterval(15*time.Millisecond),
		)
		if code != 0 {
			t.Fatalf("eri run with Gemini failed: code=%d stderr=%q", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "gemini-4-ok" {
			t.Fatalf("stdout = %q, want gemini-4-ok", stdout.String())
		}

		mu.Lock()
		raw := capturedRaw
		mu.Unlock()
		var payload struct {
			Tools []struct {
				FunctionDeclarations []struct {
					Name                 string         `json:"name"`
					Parameters           map[string]any `json:"parameters"`
					ParametersJSONSchema map[string]any `json:"parametersJsonSchema"`
				} `json:"functionDeclarations"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("unmarshal gemini wire payload: %v\nraw=%s", err, string(raw))
		}
		if len(payload.Tools) != 1 || len(payload.Tools[0].FunctionDeclarations) != 3 {
			t.Fatalf("gemini tools = %+v, want 3 declarations (edit/read/write)", payload.Tools)
		}
		var names []string
		for _, decl := range payload.Tools[0].FunctionDeclarations {
			names = append(names, decl.Name)
			if decl.Parameters != nil {
				t.Fatalf("tool %q must not emit legacy Gemini parameters field: %+v", decl.Name, decl.Parameters)
			}
			if ap, ok := decl.ParametersJSONSchema["additionalProperties"].(bool); !ok || ap {
				t.Fatalf("tool %q parametersJsonSchema.additionalProperties = %#v, want false", decl.Name, decl.ParametersJSONSchema["additionalProperties"])
			}
		}
		if !slices.Equal(names, []string{"edit", "read", "write"}) {
			t.Fatalf("tool names = %v, want [edit read write]", names)
		}
	})
}

// TestHostToolsReadPaginationInlineBudgetAndHomeParent guards P0-1 and P1-1 end-to-end through the
// wired host ReadTool/WriteTool and ActionExecutor:
//  1. "~/../shared/target.txt" writes the real parent sibling and leaves the decoy inside $HOME intact;
//  2. a >48 KiB single-line file paginates losslessly via next_offset without dropping its tail;
//  3. reading an 80 KiB multi-line file with default ReadTool stays inline (blob_path == "") inside
//     core.DefaultInlineActionResultBytes (64 KiB) instead of triggering secondary blob externalization.
func TestHostToolsReadPaginationInlineBudgetAndHomeParent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. P0-1: "~/../shared/target.txt" via real WriteTool + ReadTool + workspaceToolsAdapter.
	parent := t.TempDir()
	aliceHome := filepath.Join(parent, "alice")
	sharedDir := filepath.Join(parent, "shared")
	decoyDir := filepath.Join(aliceHome, "shared")
	for _, d := range []string{sharedDir, decoyDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	sharedFile := filepath.Join(sharedDir, "target.txt")
	decoyFile := filepath.Join(decoyDir, "target.txt")
	if err := os.WriteFile(sharedFile, []byte("shared-before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decoyFile, []byte("decoy-untouched\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.RegisterMigration(workspace.MigrationNamespace, workspace.Migrations()); err != nil {
		t.Fatal(err)
	}
	mgr, err := workspace.NewManager(st, workspace.WithUserHomeDir(aliceHome), workspace.WithScratchRoot(filepath.Join(t.TempDir(), "scratch")))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, store.Session{Title: "home-parent-sess"})
	if err != nil {
		t.Fatal(err)
	}

	adapter := newWorkspaceToolsAdapter(mgr)
	readTool := tools.NewReadTool(tools.ReadDeps{Files: adapter})
	writeTool := tools.NewWriteTool(adapter)

	rBefore, err := readTool.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameRead,
		SessionID: sess.ID,
		Input:     json.RawMessage(`{"path":"~/../shared/target.txt"}`),
	})
	if err != nil || rBefore.IsError || !strings.Contains(rBefore.Output, "shared-before") {
		t.Fatalf("read ~/../shared/target.txt = (%+v, %v)", rBefore, err)
	}
	wRes, err := writeTool.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameWrite,
		SessionID: sess.ID,
		Input:     json.RawMessage(fmt.Sprintf(`{"path":"~/../shared/target.txt","content":"shared-after\n","expected_version":%q}`, rBefore.Metadata["version"])),
	})
	if err != nil || wRes.IsError {
		t.Fatalf("write ~/../shared/target.txt = (%+v, %v)", wRes, err)
	}
	if got, _ := os.ReadFile(sharedFile); string(got) != "shared-after\n" {
		t.Fatalf("shared target = %q, want shared-after", string(got))
	}
	if got, _ := os.ReadFile(decoyFile); string(got) != "decoy-untouched\n" {
		t.Fatalf("decoy inside $HOME was unexpectedly modified: %q", string(got))
	}

	// 2. P1-1a: >48 KiB single line + LINE2 paginates losslessly via ReadTool next_offset.
	longContent := "HEAD:" + strings.Repeat("x", 70*1024) + ":TAIL_MARKER\nLINE2\n"
	longFile := filepath.Join(sharedDir, "long.txt")
	if err := os.WriteFile(longFile, []byte(longContent), 0o600); err != nil {
		t.Fatal(err)
	}
	var rebuilt strings.Builder
	offset := 1
	for pageNum := 0; ; pageNum++ {
		if pageNum > 10 {
			t.Fatalf("ReadTool long-line pagination did not terminate")
		}
		res, err := readTool.Execute(ctx, core.Call{
			ToolName:  tools.ToolNameRead,
			SessionID: sess.ID,
			Input:     json.RawMessage(fmt.Sprintf(`{"path":%q,"offset":%d}`, longFile, offset)),
		})
		if err != nil || res.IsError {
			t.Fatalf("ReadTool page offset=%d failed: (%+v, %v)", offset, res, err)
		}
		if res.Metadata["wrapped_long_lines"] != "true" {
			t.Fatalf("page offset=%d missing wrapped_long_lines=true: %+v", offset, res.Metadata)
		}
		_, body, ok := strings.Cut(res.Output, "\n---\n")
		if !ok {
			t.Fatalf("page offset=%d missing body separator:\n%s", offset, res.Output)
		}
		rebuilt.WriteString(body)
		nextStr := res.Metadata["next_offset"]
		if nextStr == "" {
			break
		}
		next, convErr := strconv.Atoi(nextStr)
		if convErr != nil || next <= offset {
			t.Fatalf("invalid next_offset %q at offset=%d", nextStr, offset)
		}
		offset = next
	}
	if rebuilt.String() != longContent {
		t.Fatalf("rebuilt long content mismatch: got %d bytes (has TAIL_MARKER=%v, has LINE2=%v), want %d bytes",
			rebuilt.Len(), strings.Contains(rebuilt.String(), "TAIL_MARKER"), strings.Contains(rebuilt.String(), "LINE2"), len(longContent))
	}

	// 3. P1-1b: Full ActionExecutor reading an 80 KiB multi-line file stays inline (blob_path == "").
	home := filepath.Join(t.TempDir(), "inline-budget-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("replay", testkit.ProviderCfg("Replay", model.WireAPIOpenAICompletions, "http://replay.local/v1", testkit.ModelCfg("r1"))); err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(wsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// ~80 KiB across 400 lines (< default 500 line limit, > 64 KiB inline cap if MaxBytes were 256 KiB).
	var bigBuf strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&bigBuf, "line-%03d: %s\n", i, strings.Repeat("a", 190))
	}
	if err := os.WriteFile(filepath.Join(wsDir, "big80k.txt"), []byte(bigBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	replay := model.NewReplayProvider([]model.ReplayTurn{
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventToolUseStart, ToolUseID: "tc_read_big", ToolName: "read"},
				{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_read_big", ToolName: "read", ToolInput: json.RawMessage(`{"path":"big80k.txt"}`)},
				{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
			},
		},
		{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "read-inline-ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
			},
		},
	})
	host, err := NewHostRuntime(home, core.WithProvider("replay", replay), core.WithPollInterval(10*time.Millisecond))
	if err != nil {
		t.Fatalf("NewHostRuntime: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err := host.Runtime.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	proj, err := host.Store.CreateProject(ctx, store.Project{Name: "InlineProj"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Workspace.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
		t.Fatal(err)
	}
	runSess, err := host.Store.CreateSession(ctx, store.Session{ProjectID: proj.ID, Title: "InlineSess", ActiveModel: "replay/r1"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := host.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "req-inline-big80k",
		SessionID:      runSess.ID,
		Text:           "read big80k.txt",
	})
	if err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	var runID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if runID == "" {
			curEv, getErr := host.Store.GetEventByID(ctx, ev.ID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			runID = curEv.RunID
		}
		if runID != "" {
			cur, getErr := host.Store.GetRun(ctx, runID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			if cur.Status == store.RunStatusCompleted {
				break
			}
			if cur.Status.IsTerminal() {
				t.Fatalf("run ended in unexpected status %q (err=%q)", cur.Status, cur.ErrorMessage)
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("timed out waiting for inbox event to bind to a run")
	}
	actions, err := host.Store.ListActionsByRun(ctx, runID)
	if err != nil || len(actions) != 1 {
		t.Fatalf("ListActionsByRun = (%+v, %v), want 1 action", actions, err)
	}
	if actions[0].State != store.ActionStateAccepted {
		t.Fatalf("action state = %q, want accepted", actions[0].State)
	}
	if actions[0].BlobPath != "" {
		t.Fatalf("80 KiB default read was unnecessarily externalized to blob %q; want inline read under 64 KiB cap", actions[0].BlobPath)
	}
}
