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
	"runtime"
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
	ctxmod "github.com/wax0629/eri/pkg/modules/context"
	"github.com/wax0629/eri/pkg/modules/knowledge"
	"github.com/wax0629/eri/pkg/modules/reliability"
	"github.com/wax0629/eri/pkg/modules/telemetry"
	"github.com/wax0629/eri/pkg/modules/web"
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

	// Shared *store.Store contract between core.Runtime and workspace.Manager, plus Processes/Git/Web exposed.
	if host.Store == nil || host.Runtime.Store() != host.Store {
		t.Fatalf("host.Runtime.Store() must be the exact same *store.Store instance as host.Store")
	}
	if host.Workspace == nil || host.Processes == nil || host.Git == nil || host.Web == nil || host.Completion != nil || host.Watchdog == nil || host.Context == nil || host.Knowledge == nil || host.Telemetry == nil {
		t.Fatalf("host default modules invalid (Completion must be nil by default): ws=%v proc=%v git=%v web=%v comp=%v wd=%v ctx=%v know=%v tel=%v",
			host.Workspace != nil, host.Processes != nil, host.Git != nil, host.Web != nil, host.Completion != nil, host.Watchdog != nil, host.Context != nil, host.Knowledge != nil, host.Telemetry != nil)
	}

	if got := host.Runtime.MaxSteps(); got != 0 {
		t.Fatalf("host.Runtime.MaxSteps() = %d, want 0 (unlimited)", got)
	}

	caps := host.Runtime.Capabilities()
	wantMods := []string{"core", ctxmod.CapabilityModule, knowledge.CapabilityModule, reliability.CapabilityModule, telemetry.CapabilityModule, web.CapabilityModule, workspace.CapabilityModule}
	if !slices.Equal(caps.Modules, wantMods) {
		t.Fatalf("Runtime.Capabilities().Modules = %v, want %v", caps.Modules, wantMods)
	}

	// Standard 6 tools registered in lexicographical order (Layer 1 prefix stability).
	wantTools := []string{
		tools.ToolNameBash,
		tools.ToolNameEdit,
		tools.ToolNameRead,
		tools.ToolNameSearch,
		tools.ToolNameTask,
		tools.ToolNameWrite,
	}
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
	if !strings.Contains(req1.System, "Eri") || !strings.Contains(req1.System, "read") || !strings.Contains(req1.System, "write") || !strings.Contains(req1.System, "edit") ||
		!strings.Contains(req1.System, "bash") || !strings.Contains(req1.System, "task") || !strings.Contains(req1.System, "search") {
		t.Fatalf("DefaultLayer1SystemPrompt missing core instructions: %q", req1.System)
	}
	tools1, _ := json.Marshal(req1.Tools)
	tools2, _ := json.Marshal(req2.Tools)
	if !bytes.Equal(tools1, tools2) {
		t.Fatalf("Layer 1 tool definitions drifted across steps")
	}

	_, acts, err := host.Store.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
		RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
		Message: store.StoredMessage{Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_blob", ToolName: "bash"}}},
		Actions: []store.Action{{ToolUseID: "call_blob", ToolName: "bash"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	blobsDir := filepath.Join(home, "blobs")
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	blobFile := acts[0].ID + ".txt"
	if err := os.WriteFile(filepath.Join(blobsDir, blobFile), []byte("blob-line-1\nblob-line-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Store.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Store.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted, BlobPath: blobFile}); err != nil {
		t.Fatal(err)
	}
	readTool, ok := host.Runtime.Tools().Get(tools.ToolNameRead)
	if !ok {
		t.Fatal("read tool not registered")
	}
	res, err := readTool.Execute(ctx, core.Call{
		ToolName:  tools.ToolNameRead,
		SessionID: sess.ID,
		Input:     json.RawMessage(fmt.Sprintf(`{"path":"blob://%s","offset":1,"limit":1}`, acts[0].ID)),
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
	if _, err := host.Workspace.BindProjectDir(ctx, proj.ID, wsDir); err != nil {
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
		if !slices.Contains(caps.Modules, workspace.CapabilityModule) || !slices.Contains(caps.Modules, web.CapabilityModule) {
			cancel()
			<-doneCh
			t.Fatalf("GET /api/capabilities modules = %v, want %s and %s", caps.Modules, workspace.CapabilityModule, web.CapabilityModule)
		}

		// 2. Create project, bind workspace dir, read file over HTTP.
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
		postJSON(http.MethodPut, baseURL+"/api/projects/"+proj.ID+"/workspace", map[string]any{"root_path": wsDir})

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
		wantAllTools := []string{"bash", "edit", "read", "search", "task", "write"}
		if !slices.Equal(gotTools, wantAllTools) {
			cancel()
			<-doneCh
			t.Fatalf("serve tools = %v, want %v", gotTools, wantAllTools)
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
		wantAllTools := []string{"bash", "edit", "read", "search", "task", "write"}
		if !slices.Equal(seenTools, wantAllTools) {
			t.Fatalf("standalone tools = %v, want %v", seenTools, wantAllTools)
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
		if len(payload.Tools) != 1 || len(payload.Tools[0].FunctionDeclarations) != 6 {
			t.Fatalf("gemini tools = %+v, want 6 declarations (bash/edit/read/search/task/write)", payload.Tools)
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
		wantGeminiTools := []string{"bash", "edit", "read", "search", "task", "write"}
		if !slices.Equal(names, wantGeminiTools) {
			t.Fatalf("tool names = %v, want %v", names, wantGeminiTools)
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

func hostTestLongCmd() string {
	if runtime.GOOS == "windows" {
		return "ping -n 30 127.0.0.1 >nul"
	}
	return "sleep 30"
}

func hostTestEchoLoopCmd() string {
	if runtime.GOOS == "windows" {
		return `cmd /d /v:on /c "echo START& for /l %i in (1,0,2) do @(set line=& set /p line=& if errorlevel 1 (exit /b 0) else echo ECHO:!line!)"`
	}
	return `printf 'START\n'; while IFS= read -r line; do printf 'ECHO:%s\n' "$line"; done`
}

func TestProcessToolsAdapterAndSessionIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil adapter returns ErrCapabilityUnavailable on all methods.
	nilAdapter := newProcessToolsAdapter(nil)
	if _, err := nilAdapter.RunBash(ctx, tools.RunBashRequest{Command: "echo hi"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil RunBash err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.ListTasks(ctx, tools.ListTasksRequest{}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil ListTasks err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.GetTask(ctx, tools.GetTaskRequest{TaskID: "tsk_1"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil GetTask err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.ReadTaskOutput(ctx, tools.ReadTaskOutputRequest{TaskID: "tsk_1"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil ReadTaskOutput err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.WriteTaskInput(ctx, tools.WriteTaskInputRequest{TaskID: "tsk_1", Data: "x"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil WriteTaskInput err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.StopTask(ctx, tools.StopTaskRequest{TaskID: "tsk_1"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil StopTask err = %v, want ErrCapabilityUnavailable", err)
	}

	home := filepath.Join(t.TempDir(), "proc-adapter-home")
	host, err := NewHostRuntimeWithOptions(home, HostOptions{
		ProcessOptions: []workspace.ProcessOption{
			workspace.WithGracefulStopTimeout(250 * time.Millisecond),
		},
	})
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })

	sessA, err := host.Store.CreateSession(ctx, store.Session{Title: "SessA"})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := host.Store.CreateSession(ctx, store.Session{Title: "SessB"})
	if err != nil {
		t.Fatal(err)
	}

	adapter := newProcessToolsAdapter(host.Processes)

	// 1. Synchronous command succeeds.
	syncRes, err := adapter.RunBash(ctx, tools.RunBashRequest{
		SessionID:           sessA.ID,
		Command:             "echo host-sync-ok",
		ForegroundTimeoutMs: 3000,
		TimeoutMs:           5000,
	})
	if err != nil || syncRes.Backgrounded || syncRes.Status != tools.TaskStatusExited || !strings.Contains(syncRes.Output, "host-sync-ok") {
		t.Fatalf("sync RunBash = (%+v, %v)", syncRes, err)
	}

	// 2. Background interactive command -> list/get/input/output/stop + cross-session isolation.
	bgRes, err := adapter.RunBash(ctx, tools.RunBashRequest{
		SessionID:           sessA.ID,
		Command:             hostTestEchoLoopCmd(),
		ForegroundTimeoutMs: 100,
	})
	if err != nil || !bgRes.Backgrounded || bgRes.Status != tools.TaskStatusRunning || bgRes.TaskID == "" {
		t.Fatalf("bg RunBash = (%+v, %v)", bgRes, err)
	}

	listA, err := adapter.ListTasks(ctx, tools.ListTasksRequest{SessionID: sessA.ID, IncludeFinished: true})
	if err != nil || len(listA.Tasks) != 2 || listA.Tasks[0].Kind != hostTaskKindBash {
		t.Fatalf("ListTasks(A) = (%+v, %v), want 2 tasks", listA, err)
	}
	listB, err := adapter.ListTasks(ctx, tools.ListTasksRequest{SessionID: sessB.ID, IncludeFinished: true})
	if err != nil || len(listB.Tasks) != 0 {
		t.Fatalf("ListTasks(B) = (%+v, %v), want 0 tasks", listB, err)
	}

	// Cross-session access to sessA's task from sessB must fail with tools.ErrTaskNotFound.
	if _, err := adapter.GetTask(ctx, tools.GetTaskRequest{SessionID: sessB.ID, TaskID: bgRes.TaskID}); !errors.Is(err, tools.ErrTaskNotFound) {
		t.Fatalf("cross-session GetTask err = %v, want tools.ErrTaskNotFound", err)
	}
	if _, err := adapter.ReadTaskOutput(ctx, tools.ReadTaskOutputRequest{SessionID: sessB.ID, TaskID: bgRes.TaskID}); !errors.Is(err, tools.ErrTaskNotFound) {
		t.Fatalf("cross-session ReadTaskOutput err = %v, want tools.ErrTaskNotFound", err)
	}
	if _, err := adapter.WriteTaskInput(ctx, tools.WriteTaskInputRequest{SessionID: sessB.ID, TaskID: bgRes.TaskID, Data: "nope\n"}); !errors.Is(err, tools.ErrTaskNotFound) {
		t.Fatalf("cross-session WriteTaskInput err = %v, want tools.ErrTaskNotFound", err)
	}
	if _, err := adapter.StopTask(ctx, tools.StopTaskRequest{SessionID: sessB.ID, TaskID: bgRes.TaskID}); !errors.Is(err, tools.ErrTaskNotFound) {
		t.Fatalf("cross-session StopTask err = %v, want tools.ErrTaskNotFound", err)
	}

	// Same-session input, incremental output, and stop.
	inRes, err := adapter.WriteTaskInput(ctx, tools.WriteTaskInputRequest{
		SessionID: sessA.ID,
		TaskID:    bgRes.TaskID,
		Data:      "ping-proc\n",
	})
	if err != nil || inRes.BytesWritten != len("ping-proc\n") {
		t.Fatalf("WriteTaskInput = (%+v, %v)", inRes, err)
	}

	var outBuf strings.Builder
	var off int64
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		chunk, rErr := adapter.ReadTaskOutput(ctx, tools.ReadTaskOutputRequest{
			SessionID:  sessA.ID,
			TaskID:     bgRes.TaskID,
			Offset:     off,
			LimitBytes: 128,
		})
		if rErr != nil {
			t.Fatalf("ReadTaskOutput: %v", rErr)
		}
		outBuf.WriteString(chunk.Output)
		off = chunk.NextOffset
		if strings.Contains(outBuf.String(), "ECHO:ping-proc") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(outBuf.String(), "ECHO:ping-proc") {
		t.Fatalf("ReadTaskOutput accumulated = %q, want ECHO:ping-proc", outBuf.String())
	}

	stopped, err := adapter.StopTask(ctx, tools.StopTaskRequest{SessionID: sessA.ID, TaskID: bgRes.TaskID})
	if err != nil || stopped.Status != tools.TaskStatusStopped {
		t.Fatalf("StopTask = (%+v, %v), want stopped", stopped, err)
	}
	if _, err := adapter.WriteTaskInput(ctx, tools.WriteTaskInputRequest{SessionID: sessA.ID, TaskID: bgRes.TaskID, Data: "late\n"}); !errors.Is(err, tools.ErrTaskNotRunning) {
		t.Fatalf("WriteTaskInput after stop err = %v, want tools.ErrTaskNotRunning", err)
	}

	// 3. Dedicated missing workspace maps to tools.ErrDedicatedWorkspaceMissing (#5 §3.2 #3).
	dedDir := filepath.Join(t.TempDir(), "missing-wt")
	if err := os.MkdirAll(dedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Workspace.BindSessionDir(ctx, sessB.ID, dedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dedDir); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.RunBash(ctx, tools.RunBashRequest{SessionID: sessB.ID, Command: "echo should-fail"}); !errors.Is(err, tools.ErrDedicatedWorkspaceMissing) {
		t.Fatalf("RunBash missing dedicated dir err = %v, want tools.ErrDedicatedWorkspaceMissing", err)
	}
}

func TestWebToolsAdapterAndErrorMapping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil adapter returns ErrCapabilityUnavailable.
	nilAdapter := newWebToolsAdapter(nil)
	if _, err := nilAdapter.ReadWeb(ctx, tools.ReadWebRequest{URL: "https://example.com"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil ReadWeb err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := nilAdapter.SearchWeb(ctx, tools.SearchWebRequest{Query: "eri"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("nil SearchWeb err = %v, want ErrCapabilityUnavailable", err)
	}

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Doc","url":"http://example.test/page","snippet":"Hello web","published_at":"2026-12-01"}]}`)
		case "/redir":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html><head><title>Final Page</title></head><body><main><p>Line One</p><p>Line Two</p></main></body></html>")
		case "/missing":
			http.NotFound(w, r)
		case "/bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x00, 0x01, 0x02, 0x03})
		default:
			http.NotFound(w, r)
		}
	}))
	defer stub.Close()

	wc, err := web.NewClient(
		web.WithAllowPrivateNetworksForTesting(),
		web.WithSearchConfig(web.SearchConfig{
			Provider: web.SearchProviderJSON,
			Endpoint: stub.URL + "/search",
		}),
	)
	if err != nil {
		t.Fatalf("web.NewClient: %v", err)
	}
	defer func() { _ = wc.Close(ctx) }()

	adapter := newWebToolsAdapter(wc)

	searchRes, err := adapter.SearchWeb(ctx, tools.SearchWebRequest{Query: "eri", MaxResults: 3})
	if err != nil || len(searchRes.Hits) != 1 || searchRes.Hits[0].Title != "Doc" || searchRes.Hits[0].URL != "http://example.test/page" {
		t.Fatalf("SearchWeb = (%+v, %v)", searchRes, err)
	}

	pageRes, err := adapter.ReadWeb(ctx, tools.ReadWebRequest{URL: stub.URL + "/redir", Offset: 1, Limit: 20})
	if err != nil || pageRes.FinalURL != stub.URL+"/final" || pageRes.Title != "Final Page" || !strings.Contains(pageRes.Content, "Line One") {
		t.Fatalf("ReadWeb redirect = (%+v, %v)", pageRes, err)
	}

	if _, err := adapter.ReadWeb(ctx, tools.ReadWebRequest{URL: stub.URL + "/missing"}); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("ReadWeb 404 err = %v, want tools.ErrNotFound", err)
	}
	if _, err := adapter.ReadWeb(ctx, tools.ReadWebRequest{URL: stub.URL + "/bin"}); !errors.Is(err, tools.ErrBinaryFile) {
		t.Fatalf("ReadWeb binary err = %v, want tools.ErrBinaryFile", err)
	}

	// Disabled search maps web.ErrSearchUnavailable -> tools.ErrCapabilityUnavailable.
	disabledClient, err := web.NewClient(web.WithSearchConfig(web.SearchConfig{Provider: web.SearchProviderDisabled}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disabledClient.Close(ctx) }()
	if _, err := newWebToolsAdapter(disabledClient).SearchWeb(ctx, tools.SearchWebRequest{Query: "test"}); !errors.Is(err, tools.ErrCapabilityUnavailable) {
		t.Fatalf("disabled SearchWeb err = %v, want tools.ErrCapabilityUnavailable", err)
	}
}

func TestHostRuntimeReadOnlyProfileAllowsTaskInspectBlocksMutating(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := filepath.Join(t.TempDir(), "readonly-profile-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("replay", testkit.ProviderCfg("Replay", model.WireAPIOpenAICompletions, "http://replay.local/v1", testkit.ModelCfg("r1"))); err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		observedTools  []string
		observedBlocks int
	)
	replay := &cliScriptedProvider{
		streamFn: func(_ context.Context, req *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			if len(observedTools) == 0 {
				for _, td := range req.Tools {
					observedTools = append(observedTools, td.Name)
				}
			}
			observedBlocks++
			turn := observedBlocks
			mu.Unlock()

			ch := make(chan model.StreamEvent, 12)
			if turn == 1 {
				// 1) task(list) -> allowed (read-only unknown allowlisted)
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_task_list", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_task_list", ToolName: "task", ToolInput: json.RawMessage(`{"action":"list"}`)}
				// 2) task(stop) -> BLOCKED (mutating under readonly)
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_task_stop", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_task_stop", ToolName: "task", ToolInput: json.RawMessage(`{"action":"stop","task_id":"tsk_1"}`)}
				// 3) task(input) -> BLOCKED (mutating under readonly)
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_task_input", ToolName: "task"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_task_input", ToolName: "task", ToolInput: json.RawMessage(`{"action":"input","task_id":"tsk_1","data":"hi"}`)}
				// 4) bash -> BLOCKED (mutating under readonly)
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_bash", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_bash", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"echo nope"}`)}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
			} else {
				ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "readonly-verified"}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
			}
			close(ch)
			return ch, nil
		},
	}

	host, err := NewHostRuntime(
		home,
		core.WithProvider("replay", replay),
		core.WithDefaultToolProfile(core.ToolProfileReadOnly),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntime: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err := host.Runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}

	sess, err := host.Store.CreateSession(ctx, store.Session{Title: "ReadOnlySess", ActiveModel: "replay/r1"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := host.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "req-readonly-profile",
		SessionID:      sess.ID,
		Text:           "check readonly profile",
	})
	if err != nil {
		t.Fatal(err)
	}

	var runID string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if runID == "" {
			if curEv, err := host.Store.GetEventByID(ctx, ev.ID); err == nil {
				runID = curEv.RunID
			}
		}
		if runID != "" {
			if curRun, err := host.Store.GetRun(ctx, runID); err == nil && curRun.Status.IsTerminal() {
				if curRun.Status != store.RunStatusCompleted {
					t.Fatalf("run status = %q, want completed", curRun.Status)
				}
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("timed out waiting for readonly run")
	}

	mu.Lock()
	gotTools := slices.Clone(observedTools)
	mu.Unlock()
	// Readonly profile exposes only read, search, task (never bash, edit, write).
	if !slices.Equal(gotTools, []string{"read", "search", "task"}) {
		t.Fatalf("readonly exposed tools = %v, want [read search task]", gotTools)
	}

	actions, err := host.Store.ListActionsByRun(ctx, runID)
	if err != nil || len(actions) != 4 {
		t.Fatalf("actions = (%+v, %v), want 4", actions, err)
	}
	wantStates := map[string]store.ActionState{
		"tc_task_list":  store.ActionStateAccepted,
		"tc_task_stop":  store.ActionStateBlocked,
		"tc_task_input": store.ActionStateBlocked,
		"tc_bash":       store.ActionStateBlocked,
	}
	for _, a := range actions {
		want, ok := wantStates[a.ToolUseID]
		if !ok || a.State != want {
			t.Fatalf("action %s (%s) state = %q, want %q", a.ToolUseID, a.ToolName, a.State, want)
		}
	}
}

func TestHostRuntimeRunAbortReapsNonDaemonsAndShutdownReapsAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := filepath.Join(t.TempDir(), "abort-reap-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("replay", testkit.ProviderCfg("Replay", model.WireAPIOpenAICompletions, "http://replay.local/v1", testkit.ModelCfg("r1"))); err != nil {
		t.Fatal(err)
	}

	turn2Entered := make(chan struct{})
	var turnCount int
	var mu sync.Mutex
	prov := &cliScriptedProvider{
		streamFn: func(sCtx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			turnCount++
			cur := turnCount
			mu.Unlock()

			ch := make(chan model.StreamEvent, 8)
			if cur == 1 {
				nonDaemonArgs, _ := json.Marshal(map[string]any{
					"command":               hostTestLongCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                false,
				})
				daemonArgs, _ := json.Marshal(map[string]any{
					"command":               hostTestLongCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                true,
				})
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_bg_tmp", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_bg_tmp", ToolName: "bash", ToolInput: nonDaemonArgs}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_bg_daemon", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_bg_daemon", ToolName: "bash", ToolInput: daemonArgs}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil
			}
			// Turn 2 blocks until the Run is aborted.
			close(turn2Entered)
			go func() {
				defer close(ch)
				<-sCtx.Done()
			}()
			return ch, nil
		},
	}

	host, err := NewHostRuntimeWithOptions(
		home,
		HostOptions{
			ProcessOptions: []workspace.ProcessOption{
				workspace.WithGracefulStopTimeout(250 * time.Millisecond),
			},
		},
		core.WithProvider("replay", prov),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err := host.Runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}

	sess, err := host.Store.CreateSession(ctx, store.Session{Title: "AbortReapSess", ActiveModel: "replay/r1"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := host.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "req-abort-reap",
		SessionID:      sess.ID,
		Text:           "start temp and daemon tasks",
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-turn2Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 2 to enter")
	}

	curEv, err := host.Store.GetEventByID(ctx, ev.ID)
	if err != nil || curEv.RunID == "" {
		t.Fatalf("GetEventByID = (%+v, %v)", curEv, err)
	}
	aborted, err := host.Runtime.AbortRun(ctx, curEv.RunID)
	if err != nil || !aborted {
		t.Fatalf("AbortRun = (%v, %v), want true", aborted, err)
	}

	// Wait for Run to reach aborted status.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		r, rErr := host.Store.GetRun(ctx, curEv.RunID)
		if rErr == nil && r.Status == store.RunStatusAborted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Non-daemon task must be reaped to stopped; daemon task must stay running!
	var nonDaemonID, daemonID string
	for _, snap := range host.Processes.ListTasks(workspace.TaskListFilter{SessionID: sess.ID, IncludeFinished: true}) {
		if snap.Daemon {
			daemonID = snap.TaskID
		} else {
			nonDaemonID = snap.TaskID
		}
	}
	if nonDaemonID == "" || daemonID == "" {
		t.Fatalf("expected both non-daemon and daemon tasks, got nonDaemon=%q daemon=%q", nonDaemonID, daemonID)
	}

	reaped := false
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		ndSnap, gErr := host.Processes.GetTask(nonDaemonID)
		if gErr == nil && ndSnap.Status == workspace.TaskStatusStopped {
			reaped = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !reaped {
		ndSnap, _ := host.Processes.GetTask(nonDaemonID)
		t.Fatalf("non-daemon task %s was not reaped after Run abort: %+v", nonDaemonID, ndSnap)
	}
	dSnap, err := host.Processes.GetTask(daemonID)
	if err != nil || dSnap.Status != workspace.TaskStatusRunning {
		t.Fatalf("daemon task %s after Run abort = (%+v, %v), want still running", daemonID, dSnap, err)
	}

	// HostRuntime.Close triggers Runtime.Shutdown Step 2 ProcessReaper -> reaps daemon too, before closing Store!
	if err := host.Close(); err != nil {
		t.Fatalf("host.Close: %v", err)
	}
	dAfter, err := host.Processes.GetTask(daemonID)
	if err != nil || dAfter.Status != workspace.TaskStatusStopped {
		t.Fatalf("daemon task %s after host.Close = (%+v, %v), want stopped", daemonID, dAfter, err)
	}
	if host.Store.DB() != nil {
		t.Fatal("host.Store should be closed after host.Close")
	}
}

func TestHostRuntimeInFlightRunArchiveFallbackAndDeletedSessionBashGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := filepath.Join(t.TempDir(), "archive-fallback-home")
	reg, err := model.OpenModelRegistry(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.UpsertProvider("replay", testkit.ProviderCfg("Replay", model.WireAPIOpenAICompletions, "http://replay.local/v1", testkit.ModelCfg("r1"))); err != nil {
		t.Fatal(err)
	}

	step1Entered := make(chan struct{})
	releaseStep1 := make(chan struct{})
	var mu sync.Mutex
	var stepCount int
	prov := &cliScriptedProvider{
		streamFn: func(sCtx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
			mu.Lock()
			stepCount++
			cur := stepCount
			mu.Unlock()

			ch := make(chan model.StreamEvent, 8)
			if cur == 1 {
				close(step1Entered)
				select {
				case <-releaseStep1:
				case <-sCtx.Done():
					close(ch)
					return ch, sCtx.Err()
				}
				daemonArgs, _ := json.Marshal(map[string]any{
					"command":               hostTestLongCmd(),
					"foreground_timeout_ms": 80,
					"daemon":                true,
				})
				ch <- model.StreamEvent{Type: model.StreamEventToolUseStart, ToolUseID: "tc_post_archive_daemon", ToolName: "bash"}
				ch <- model.StreamEvent{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_post_archive_daemon", ToolName: "bash", ToolInput: daemonArgs}
				ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse}
				close(ch)
				return ch, nil
			}
			ch <- model.StreamEvent{Type: model.StreamEventTextDelta, Delta: "finished-after-archive"}
			ch <- model.StreamEvent{Type: model.StreamEventDone, StopReason: model.StopReasonStop}
			close(ch)
			return ch, nil
		},
	}

	host, err := NewHostRuntimeWithOptions(
		home,
		HostOptions{
			ProcessOptions: []workspace.ProcessOption{
				workspace.WithGracefulStopTimeout(250 * time.Millisecond),
			},
		},
		core.WithProvider("replay", prov),
		core.WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err := host.Runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}

	sess, err := host.Store.CreateSession(ctx, store.Session{Title: "ArchiveInFlight", ActiveModel: "replay/r1"})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := host.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "req-archive-inflight",
		SessionID:      sess.ID,
		Text:           "spawn daemon after archive",
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-step1Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for step 1")
	}

	// Archive the session while the Run is still in flight; then release the Run so it spawns a
	// daemon=true task and completes normally (status=completed).
	now := time.Now().UTC()
	sess.ArchivedAt = &now
	if _, err := host.Store.UpdateSession(ctx, sess); err != nil {
		t.Fatalf("UpdateSession(archive): %v", err)
	}
	close(releaseStep1)

	var runID string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		curEv, gErr := host.Store.GetEventByID(ctx, ev.ID)
		if gErr == nil && curEv.RunID != "" {
			runID = curEv.RunID
			r, rErr := host.Store.GetRun(ctx, runID)
			if rErr == nil && r.Status == store.RunStatusCompleted {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if runID == "" {
		t.Fatal("runID was not assigned")
	}

	// runAbortReaper must catch the terminal EventRunFinished on the archived session and reap the
	// daemon spawned after archiving.
	reaped := false
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		tasks := host.Processes.ListTasks(workspace.TaskListFilter{SessionID: sess.ID, IncludeFinished: true})
		if len(tasks) == 1 && tasks[0].Daemon && tasks[0].Status == workspace.TaskStatusStopped {
			reaped = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !reaped {
		t.Fatalf("post-archive daemon was not reaped after Run completed: %+v",
			host.Processes.ListTasks(workspace.TaskListFilter{SessionID: sess.ID, IncludeFinished: true}))
	}

	// Also verify processToolsAdapter.RunBash stops a newly backgrounded task if the session is
	// deleted concurrently before RunBash returns. Use WithOnTaskChange so DeleteSession executes
	// deterministically after procStartTask registers the task and strictly before fgTimer fires.
	sessDel, err := host.Store.CreateSession(ctx, store.Session{Title: "DeletedMidBash"})
	if err != nil {
		t.Fatal(err)
	}
	var deleteOnce sync.Once
	delPM, err := workspace.NewProcessManager(
		host.Workspace,
		workspace.WithGracefulStopTimeout(250*time.Millisecond),
		workspace.WithOnTaskChange(func(snap workspace.TaskSnapshot) {
			if snap.SessionID == sessDel.ID && snap.Status == workspace.TaskStatusRunning {
				deleteOnce.Do(func() {
					_ = host.Store.DeleteSession(context.Background(), sessDel.ID)
				})
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewProcessManager(delPM): %v", err)
	}
	t.Cleanup(func() { _ = delPM.Close(context.Background()) })

	adapter := newProcessToolsAdapter(delPM, host.Store)
	_, bashErr := adapter.RunBash(ctx, tools.RunBashRequest{
		SessionID:           sessDel.ID,
		Command:             hostTestLongCmd(),
		ForegroundTimeoutMs: 80,
		Daemon:              true,
	})
	if !errors.Is(bashErr, tools.ErrNotFound) {
		t.Fatalf("RunBash on concurrently deleted session err = %v, want tools.ErrNotFound", bashErr)
	}
	if running := delPM.ListTasks(workspace.TaskListFilter{SessionID: sessDel.ID, IncludeFinished: false}); len(running) != 0 {
		t.Fatalf("deleted session left running tasks: %+v", running)
	}
}

func TestHostRuntimeSlowConsumerResyncReconcilesAbortedAndArchivedTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := filepath.Join(t.TempDir(), "slow-consumer-reconcile-home")
	host, err := NewHostRuntimeWithOptions(
		home,
		HostOptions{
			ProcessOptions: []workspace.ProcessOption{
				workspace.WithGracefulStopTimeout(250 * time.Millisecond),
			},
		},
	)
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = host.Close() })

	// Session 1: active Run in store that will transition directly to aborted in SQLite without
	// publishing EventRunFinished (simulating a dropped event during a slow_consumer gap).
	sessActive, err := host.Store.CreateSession(ctx, store.Session{Title: "SlowConsumerActive"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := host.Store.CreateRun(ctx, store.Run{
		SessionID:   sessActive.ID,
		Status:      store.RunStatusQueued,
		ToolProfile: string(core.ToolProfileFull),
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err = host.Store.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		ToStatus:      store.RunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	nonDaemonRes, err := host.Processes.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sessActive.ID,
		RunID:             run.ID,
		Command:           hostTestLongCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
		Daemon:            false,
	})
	if err != nil || !nonDaemonRes.Backgrounded {
		t.Fatalf("start non-daemon = (%+v, %v)", nonDaemonRes, err)
	}
	daemonRes, err := host.Processes.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sessActive.ID,
		RunID:             run.ID,
		Command:           hostTestLongCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
		Daemon:            true,
	})
	if err != nil || !daemonRes.Backgrounded {
		t.Fatalf("start daemon = (%+v, %v)", daemonRes, err)
	}

	// Session 2: archived in SQLite while a daemon task is still running (simulating a missed event).
	sessArch, err := host.Store.CreateSession(ctx, store.Session{Title: "SlowConsumerArchived"})
	if err != nil {
		t.Fatal(err)
	}
	archDaemonRes, err := host.Processes.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sessArch.ID,
		Command:           hostTestLongCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
		Daemon:            true,
	})
	if err != nil || !archDaemonRes.Backgrounded {
		t.Fatalf("start archived session daemon = (%+v, %v)", archDaemonRes, err)
	}

	// Mark run aborted and sessArch archived directly in SQLite (bypassing EventBus).
	if _, err := host.Store.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID:         run.ID,
		ExpectedEpoch: run.Epoch,
		ToStatus:      store.RunStatusAborted,
		StopReason:    model.StopReasonAborted,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sessArch.ArchivedAt = &now
	if _, err := host.Store.UpdateSession(ctx, sessArch); err != nil {
		t.Fatal(err)
	}

	// Start a dedicated watcher with BufferSize=2 and a deterministic stall gate on the first
	// event so publishing 3+ frames deterministically triggers EventResyncRequired(slow_consumer).
	firstEventEntered := make(chan struct{})
	releaseFirstEvent := make(chan struct{})
	var firstOnce sync.Once
	reaper := newRunAbortReaper(host.Processes)
	reaper.bufferSize = 2
	reaper.onEvent = func(ev core.Event) {
		if ev.Type == core.EventStreamEvent {
			firstOnce.Do(func() {
				close(firstEventEntered)
				<-releaseFirstEvent
			})
		}
	}
	if err := reaper.Start(host.Runtime); err != nil {
		t.Fatalf("reaper.Start: %v", err)
	}
	t.Cleanup(func() { _ = reaper.Stop(context.Background()) })

	// Flood while the watcher is stalled on event #1 to force slow_consumer on its subscription.
	floodPayload := json.RawMessage(`{"delta":"x"}`)
	_, _ = host.Runtime.Events().Publish(core.Event{
		Type:      core.EventStreamEvent,
		SessionID: "sess_noise",
		Data:      floodPayload,
	})
	select {
	case <-firstEventEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for watcher to enter stall gate")
	}
	for range 8 {
		_, _ = host.Runtime.Events().Publish(core.Event{
			Type:      core.EventStreamEvent,
			SessionID: "sess_noise",
			Data:      floodPayload,
		})
	}
	close(releaseFirstEvent)

	// Wait for post-resync reconciliation to reap non-daemon of aborted run and daemon of archived session.
	reconciled := false
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		ndSnap, _ := host.Processes.GetTask(nonDaemonRes.TaskID)
		arSnap, _ := host.Processes.GetTask(archDaemonRes.TaskID)
		if ndSnap.Status == workspace.TaskStatusStopped && arSnap.Status == workspace.TaskStatusStopped {
			reconciled = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !reconciled {
		ndSnap, _ := host.Processes.GetTask(nonDaemonRes.TaskID)
		arSnap, _ := host.Processes.GetTask(archDaemonRes.TaskID)
		t.Fatalf("post-resync reconciliation missed tasks: nonDaemon=%+v archivedDaemon=%+v", ndSnap, arSnap)
	}

	// Same-Run daemon on the still-active session must remain running!
	dSnap, err := host.Processes.GetTask(daemonRes.TaskID)
	if err != nil || dSnap.Status != workspace.TaskStatusRunning {
		t.Fatalf("active session daemon after resync = (%+v, %v), want running", dSnap, err)
	}
}

func TestHostRuntimeReliabilityAdaptersConfigAndTaskWakeupBridge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Invalid CompletionConfig (when explicitly opted in) / WatchdogConfig fail cleanly during host construction.
	if _, err := NewHostRuntimeWithOptions(filepath.Join(t.TempDir(), "bad-comp"), HostOptions{
		EnableCompletion: true,
		CompletionConfig: reliability.CompletionConfig{MaxChecks: -1},
	}); err == nil {
		t.Fatal("NewHostRuntimeWithOptions(invalid CompletionConfig) expected error")
	}
	optInReplay := model.NewReplayProvider([]model.ReplayTurn{
		{Events: []model.StreamEvent{
			{Type: model.StreamEventToolUseStart, ToolUseID: "tc_optin_miss", ToolName: "read"},
			{Type: model.StreamEventToolUseEnd, ToolUseID: "tc_optin_miss", ToolName: "read", ToolInput: json.RawMessage(`{"path":"missing-for-optin.txt"}`)},
			{Type: model.StreamEventDone, StopReason: model.StopReasonToolUse},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "All done."},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
		{Events: []model.StreamEvent{
			{Type: model.StreamEventTextDelta, Delta: "Blocked by missing file."},
			{Type: model.StreamEventDone, StopReason: model.StopReasonStop},
		}},
	})
	optInHost, err := NewHostRuntimeWithOptions(filepath.Join(t.TempDir(), "optin-comp"), HostOptions{
		EnableCompletion: true,
	}, core.WithProvider("replay", optInReplay), core.WithPollInterval(10*time.Millisecond))
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions(EnableCompletion: true): %v", err)
	}
	if optInHost.Completion == nil {
		_ = optInHost.Close()
		t.Fatal("HostOptions.EnableCompletion=true must wire non-nil Completion")
	}
	if err := optInHost.Runtime.Start(ctx); err != nil {
		_ = optInHost.Close()
		t.Fatalf("optInHost.Start: %v", err)
	}
	optInSess, err := optInHost.Store.CreateSession(ctx, store.Session{Title: "optin-comp-sess", ActiveModel: "replay/r1"})
	if err != nil {
		_ = optInHost.Close()
		t.Fatal(err)
	}
	optInEv, _, err := optInHost.Runtime.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "req-optin-comp",
		SessionID:      optInSess.ID,
		Text:           "read missing file",
	})
	if err != nil {
		_ = optInHost.Close()
		t.Fatal(err)
	}
	var optInRunID string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if optInRunID == "" {
			if curEv, gErr := optInHost.Store.GetEventByID(ctx, optInEv.ID); gErr == nil {
				optInRunID = curEv.RunID
			}
		}
		if optInRunID != "" {
			if curRun, gErr := optInHost.Store.GetRun(ctx, optInRunID); gErr == nil && curRun.Status.IsTerminal() {
				if curRun.Status != store.RunStatusCompleted {
					_ = optInHost.Close()
					t.Fatalf("opt-in completion run status=%s err=%s", curRun.Status, curRun.ErrorMessage)
				}
				break
			}
		}
	}
	optInMsgs, err := optInHost.Store.ListMessages(ctx, optInSess.ID)
	if err != nil {
		_ = optInHost.Close()
		t.Fatal(err)
	}
	hasCompCheck := false
	for _, m := range optInMsgs {
		if m.Role == model.RoleUser && core.MessageSource(m.Metadata) == core.MessageSourceCompletionCheck {
			hasCompCheck = true
			break
		}
	}
	if len(optInReplay.Calls()) != 3 || !hasCompCheck {
		_ = optInHost.Close()
		t.Fatalf("opt-in CompletionChecker did not trigger follow-up: calls=%d hasCompCheck=%v", len(optInReplay.Calls()), hasCompCheck)
	}
	if err := optInHost.Close(); err != nil {
		t.Fatalf("optInHost.Close: %v", err)
	}
	if _, err := NewHostRuntimeWithOptions(filepath.Join(t.TempDir(), "bad-wd"), HostOptions{
		WatchdogConfig: reliability.WatchdogConfig{StallThreshold: 1},
	}); err == nil {
		t.Fatal("NewHostRuntimeWithOptions(invalid WatchdogConfig) expected error")
	}

	// Explicit core.WithMaxSteps overrides host WithUnlimitedSteps().
	cappedHost, err := NewHostRuntime(filepath.Join(t.TempDir(), "capped-host"), core.WithMaxSteps(7))
	if err != nil {
		t.Fatalf("NewHostRuntime(WithMaxSteps(7)): %v", err)
	}
	if got := cappedHost.Runtime.MaxSteps(); got != 7 {
		_ = cappedHost.Close()
		t.Fatalf("cappedHost.Runtime.MaxSteps() = %d, want 7", got)
	}
	if err := cappedHost.Close(); err != nil {
		t.Fatalf("cappedHost.Close: %v", err)
	}

	// Verify processReliabilityAdapter and taskCompletionBridge end-to-end on one HostRuntime.
	var (
		changeMu       sync.Mutex
		observedStates []workspace.TaskStatus
	)
	home := filepath.Join(t.TempDir(), "rel-bridge-home")
	host, err := NewHostRuntimeWithOptions(home, HostOptions{
		ProcessOptions: []workspace.ProcessOption{
			workspace.WithDefaultForegroundTimeout(50 * time.Millisecond),
			workspace.WithGracefulStopTimeout(250 * time.Millisecond),
		},
		OnTaskChange: func(snap workspace.TaskSnapshot) {
			changeMu.Lock()
			observedStates = append(observedStates, snap.Status)
			changeMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewHostRuntimeWithOptions: %v", err)
	}
	t.Cleanup(func() {
		if err := host.Close(); err != nil {
			t.Errorf("host.Close: %v", err)
		}
	})

	sess, err := host.Store.CreateSession(ctx, store.Session{Title: "bridge-sess", ActiveModel: "mock/m1"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := host.Store.CreateRun(ctx, store.Run{
		SessionID:   sess.ID,
		ToolProfile: string(core.ToolProfileFull),
		Status:      store.RunStatusQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err = host.Store.AcquireRunLease(ctx, run.ID, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}

	// Start a short background task owned by (sess.ID, run.ID).
	releaseFile := filepath.Join(t.TempDir(), "release.flag")
	waitCmd := fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; echo done", releaseFile)
	if runtime.GOOS == "windows" {
		waitCmd = `cmd /c "for /l %i in (1,0,2) do @(if exist "` + releaseFile + `" (echo done & exit /b 0) else (ping -n 1 127.0.0.1 >nul))"`
	}
	cmdRes, err := host.Processes.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		RunID:             run.ID,
		Command:           waitCmd,
		ForegroundTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("RunCommand: %v", err)
	}
	if !cmdRes.Backgrounded || cmdRes.TaskID == "" {
		t.Fatalf("expected backgrounded task, got %+v", cmdRes)
	}

	// processReliabilityAdapter must report the running task for (sess.ID, run.ID) and honor canceled ctx.
	adapter := newProcessReliabilityAdapter(host.Processes)
	running, err := adapter.ListRunningTasks(ctx, sess.ID, run.ID)
	if err != nil {
		t.Fatalf("ListRunningTasks: %v", err)
	}
	if len(running) != 1 || running[0].TaskID != cmdRes.TaskID || running[0].Daemon {
		t.Fatalf("ListRunningTasks = %+v, want single non-daemon %s", running, cmdRes.TaskID)
	}
	if other, err := adapter.ListRunningTasks(ctx, sess.ID, "run_other"); err != nil || len(other) != 0 {
		t.Fatalf("ListRunningTasks(other run) = (%+v, %v), want empty", other, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := adapter.ListRunningTasks(canceledCtx, sess.ID, run.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListRunningTasks(canceled) err = %v, want context.Canceled", err)
	}
	if empty, err := (*processReliabilityAdapter)(nil).ListRunningTasks(ctx, sess.ID, run.ID); err != nil || len(empty) != 0 {
		t.Fatalf("nil adapter ListRunningTasks = (%+v, %v)", empty, err)
	}

	// Release the background task and verify taskCompletionBridge automatically persists
	// the targeted idempotent task_completed event in event_inbox.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("WriteFile releaseFile: %v", err)
	}

	idemKey := core.TaskCompletedIdempotencyKey(cmdRes.TaskID, run.ID)
	var persistedEv store.InboxEvent
	found := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		ev, err := host.Store.GetEvent(ctx, idemKey)
		if err == nil {
			persistedEv = ev
			found = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatalf("taskCompletionBridge did not persist task_completed event %q", idemKey)
	}
	if persistedEv.Type != core.InboxEventTypeTaskCompleted || persistedEv.SessionID != sess.ID || persistedEv.RunID != run.ID {
		t.Fatalf("persisted task_completed event = %+v", persistedEv)
	}

	// Duplicate direct notification for the same (task_id, run_id) must deduplicate cleanly.
	dupRes, err := host.Runtime.NotifyTaskCompleted(ctx, core.TaskCompletionEvent{
		TaskID:    cmdRes.TaskID,
		SessionID: sess.ID,
		RunID:     run.ID,
		Status:    string(workspace.TaskStatusExited),
	})
	if err != nil || !dupRes.Duplicate || dupRes.Woken {
		t.Fatalf("duplicate NotifyTaskCompleted = (%+v, %v), want Duplicate=true Woken=false", dupRes, err)
	}

	// Extra OnTaskChange callback must have observed both running and exited transitions.
	changeMu.Lock()
	gotStates := slices.Clone(observedStates)
	changeMu.Unlock()
	if !slices.Contains(gotStates, workspace.TaskStatusRunning) || !slices.Contains(gotStates, workspace.TaskStatusExited) {
		t.Fatalf("OnTaskChange observed states = %v, want running and exited", gotStates)
	}
}

func TestTaskCompletionBridgeRetryAndDiagnostics(t *testing.T) {
	t.Parallel()

	snap := workspace.TaskSnapshot{
		TaskID:    "tsk_retry_1",
		SessionID: "sess_retry_1",
		RunID:     "run_retry_1",
		Status:    workspace.TaskStatusExited,
	}

	t.Run("retries transient error and succeeds without warning", func(t *testing.T) {
		t.Parallel()
		b := newTaskCompletionBridge(nil)
		defer func() { _ = b.Stop(context.Background()) }()
		b.baseDelay = time.Millisecond
		b.maxAttempt = 3

		var attempts int
		var warnings int
		b.notifyFn = func(_ context.Context, _ *core.Runtime, _ core.TaskCompletionEvent) error {
			attempts++
			if attempts < 3 {
				return errors.New("sqlite busy transient")
			}
			return nil
		}
		b.warnFn = func(_ string, _ ...any) { warnings++ }

		b.deliverWithRetry(nil, toTaskCompletionEvent(snap))
		if attempts != 3 || warnings != 0 {
			t.Fatalf("attempts=%d warnings=%d, want 3 and 0", attempts, warnings)
		}
	})

	t.Run("exhausts transient retries and logs warning", func(t *testing.T) {
		t.Parallel()
		b := newTaskCompletionBridge(nil)
		defer func() { _ = b.Stop(context.Background()) }()
		b.baseDelay = time.Millisecond
		b.maxAttempt = 3

		var attempts int
		var warnMsg string
		b.notifyFn = func(_ context.Context, _ *core.Runtime, _ core.TaskCompletionEvent) error {
			attempts++
			return errors.New("persistent transient failure")
		}
		b.warnFn = func(msg string, _ ...any) { warnMsg = msg }

		b.deliverWithRetry(nil, toTaskCompletionEvent(snap))
		if attempts != 3 || !strings.Contains(warnMsg, "wakeup notification failed") {
			t.Fatalf("attempts=%d warnMsg=%q, want 3 and warning message", attempts, warnMsg)
		}
	})

	t.Run("terminal errors do not retry or warn", func(t *testing.T) {
		t.Parallel()
		for _, termErr := range []error{
			core.ErrRuntimeClosed,
			store.ErrClosed,
			store.ErrNotFound,
			store.ErrInvalidInput,
			store.ErrInvalidTransition,
		} {
			b := newTaskCompletionBridge(nil)
			b.baseDelay = time.Millisecond
			b.maxAttempt = 3
			var attempts, warnings int
			b.notifyFn = func(_ context.Context, _ *core.Runtime, _ core.TaskCompletionEvent) error {
				attempts++
				return termErr
			}
			b.warnFn = func(_ string, _ ...any) { warnings++ }

			b.deliverWithRetry(nil, toTaskCompletionEvent(snap))
			_ = b.Stop(context.Background())
			if attempts != 1 || warnings != 0 {
				t.Fatalf("err=%v: attempts=%d warnings=%d, want 1 and 0", termErr, attempts, warnings)
			}
		}
	})

	t.Run("Stop cancels pending retry backoff immediately", func(t *testing.T) {
		t.Parallel()
		b := newTaskCompletionBridge(nil)
		b.baseDelay = 5 * time.Second
		b.maxAttempt = 3

		firstCalled := make(chan struct{})
		var warnings int
		b.notifyFn = func(_ context.Context, _ *core.Runtime, _ core.TaskCompletionEvent) error {
			select {
			case <-firstCalled:
			default:
				close(firstCalled)
			}
			return errors.New("transient before shutdown")
		}
		b.warnFn = func(_ string, _ ...any) { warnings++ }

		done := make(chan struct{})
		go func() {
			b.deliverWithRetry(nil, toTaskCompletionEvent(snap))
			close(done)
		}()

		<-firstCalled
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := b.Stop(stopCtx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("deliverWithRetry did not exit promptly after Stop")
		}
		if warnings != 0 {
			t.Fatalf("warnings after Stop = %d, want 0", warnings)
		}
	})
}

func TestHostContextTelemetryAndUnifiedBlobWiring(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("invalid context or telemetry options clean up resources", func(t *testing.T) {
		t.Parallel()
		if _, err := NewHostRuntimeWithOptions(filepath.Join(t.TempDir(), "bad-ctx"), HostOptions{
			ContextConfig: ctxmod.Config{SoftWindowCap: -1},
		}); err == nil {
			t.Fatal("expected error for invalid ContextConfig")
		}
		if _, err := NewHostRuntimeWithOptions(filepath.Join(t.TempDir(), "bad-tel"), HostOptions{
			TelemetryOptions: []telemetry.RecorderOption{telemetry.WithClock(nil)},
		}); err == nil {
			t.Fatal("expected error for invalid TelemetryOptions")
		}
	})

	t.Run("unified blob reader, fork hook, and wire observer with auth redaction", func(t *testing.T) {
		t.Parallel()
		home := filepath.Join(t.TempDir(), "host-2d")
		const secret = "sk-host-secret-9876543210abcdef"
		auth, err := model.OpenAuthStore(filepath.Join(home, "auth.json"))
		if err != nil {
			t.Fatalf("OpenAuthStore: %v", err)
		}
		if err := auth.SetCredential("mock", model.AuthCredential{Type: model.AuthTypeBearer, Token: secret}); err != nil {
			t.Fatalf("SetCredential: %v", err)
		}
		replay := model.NewReplayProvider([]model.ReplayTurn{{
			Events: []model.StreamEvent{
				{Type: model.StreamEventTextDelta, Delta: "ok"},
				{Type: model.StreamEventDone, StopReason: model.StopReasonStop, Usage: &model.Usage{UncachedInputTokens: 100, OutputTokens: 10}},
			},
		}})
		host, err := NewHostRuntime(home,
			core.WithProvider("mock", replay),
			core.WithModelSpec("mock/m1", model.ModelSpec{Provider: "mock", Model: "m1", WireAPI: model.WireAPIOpenAICompletions, ContextWindow: 32000, MaxOutput: 4096}),
		)
		if err != nil {
			t.Fatalf("NewHostRuntime: %v", err)
		}
		t.Cleanup(func() { _ = host.Close() })

		sess, err := host.Store.CreateSession(ctx, store.Session{Title: "s1", ActiveModel: "mock/m1"})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		run, err := host.Store.CreateRun(ctx, store.Run{SessionID: sess.ID, ToolProfile: string(core.ToolProfileFull), Status: store.RunStatusRunning})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		msg, err := host.Store.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID, Role: model.RoleUser,
			Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "contains " + secret}},
		})
		if err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		_, acts, err := host.Store.CommitAssistantStepActions(ctx, store.CommitStepActionsParams{
			RunID: run.ID, ExpectedEpoch: run.Epoch, StepNo: 1,
			Message: store.StoredMessage{Role: model.RoleAssistant, Content: []model.ContentBlock{{Type: model.BlockTypeToolUse, ToolUseID: "call_1", ToolName: "bash"}}},
			Actions: []store.Action{{ToolUseID: "call_1", ToolName: "bash"}},
		})
		if err != nil {
			t.Fatalf("CommitAssistantStepActions: %v", err)
		}
		if _, err := host.Store.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateRunning}); err != nil {
			t.Fatalf("TransitionActionState(running): %v", err)
		}
		act, err := host.Store.TransitionActionState(ctx, store.TransitionActionParams{ActionID: acts[0].ID, ExpectedEpoch: run.Epoch, ToState: store.ActionStateAccepted, ResultContent: "INLINE_BLOB_OK\n"})
		if err != nil {
			t.Fatalf("TransitionActionState(accepted): %v", err)
		}

		readTool, ok := host.Runtime.Tools().Get(tools.ToolNameRead)
		if !ok {
			t.Fatal("read tool missing")
		}
		res, err := readTool.Execute(ctx, core.Call{
			SessionID: sess.ID, RunID: run.ID, ToolUseID: "call_read_blob", ToolName: tools.ToolNameRead,
			Input: json.RawMessage(fmt.Sprintf(`{"path":"blob://%s"}`, act.ID)),
		})
		if err != nil || res.IsError || !strings.Contains(res.Output, "INLINE_BLOB_OK") {
			t.Fatalf("read(blob://%s) = (%+v, %v), want inline content", act.ID, res, err)
		}

		if _, err := host.Context.RecordCompaction(ctx, ctxmod.CompactionRecord{
			SessionID: sess.ID, UpToSeq: msg.Seq, SummaryText: "summary-1", SummaryTokens: 10, BudgetTokens: 100, SourceEstimatedTokens: 500,
		}); err != nil {
			t.Fatalf("RecordCompaction: %v", err)
		}
		forked, err := host.Runtime.ForkSession(ctx, core.ForkRequest{SourceSessionID: sess.ID, UpToSeq: msg.Seq})
		if err != nil {
			t.Fatalf("ForkSession: %v", err)
		}
		childComp, err := host.Context.LatestCompaction(ctx, forked.ID)
		if err != nil || childComp == nil || childComp.SummaryText != "summary-1" {
			t.Fatalf("forked child compaction = (%+v, %v), want copied summary-1", childComp, err)
		}

		spec, prov, err := host.Runtime.ResolveProvider("mock/m1")
		if err != nil {
			t.Fatalf("ResolveProvider: %v", err)
		}
		ch, err := prov.Stream(ctx, &model.GenerateRequest{
			Model: spec, System: "sys",
			Messages: []model.Message{{Role: model.RoleUser, Content: []model.ContentBlock{{Type: model.BlockTypeText, Text: "probe " + secret}}}},
			Metadata: map[string]string{model.MetadataKeySessionID: sess.ID, model.MetadataKeyPurpose: string(model.UsagePurposeMain), model.MetadataKeyStepNo: "1"},
		})
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		for range ch {
		}
		calls, err := host.Telemetry.ListWireCalls(ctx, telemetry.ListWireCallsFilter{SessionID: sess.ID})
		if err != nil || len(calls) != 1 {
			t.Fatalf("ListWireCalls = (%d, %v), want 1", len(calls), err)
		}
		rec, err := host.Telemetry.ReconstructWireCall(ctx, calls[0].ID)
		if err != nil || bytes.Contains(rec.Body, []byte(secret)) || !bytes.Contains(rec.Body, []byte(telemetry.RedactedValue)) {
			t.Fatalf("reconstructed body leaked secret or missed redaction: err=%v body=%s", err, string(rec.Body))
		}
	})

	t.Run("layerHintsFromWireEvent maps layer 2 and 4 across wire APIs", func(t *testing.T) {
		t.Parallel()
		spans, _ := json.Marshal([]model.MessageLayerSpan{
			{Index: 0, Layer: 2, Role: model.RoleUser, BlockCount: 1},
			{Index: 1, Layer: 3, Role: model.RoleUser, BlockCount: 1},
			{Index: 2, Layer: 3, Role: model.RoleAssistant, BlockCount: 2},
			{Index: 3, Layer: 3, Role: model.RoleToolResult, BlockCount: 2},
			{Index: 4, Layer: 4, Role: model.RoleUser, BlockCount: 1},
		})
		meta := map[string]string{model.MetadataKeyLayerMap: string(spans)}

		antFallback := layerHintsFromWireEvent(model.WireRequestEvent{WireAPI: model.WireAPIAnthropicMessages, Metadata: meta})
		if antFallback == nil || !slices.Equal(antFallback.SummarySubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 0}}) || !slices.Equal(antFallback.DynamicTailSubBlocks, []telemetry.SubBlockRef{{MessageIndex: 2, PartIndex: 2}}) {
			t.Fatalf("anthropic fallback hints = %+v", antFallback)
		}
		antBody := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIAnthropicMessages, Metadata: meta,
			Body: []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"sum"},{"type":"text","text":"u1"},{"type":"text","text":"tail"}]}]}`),
		})
		if antBody == nil || !slices.Equal(antBody.SummarySubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 0}}) || !slices.Equal(antBody.DynamicTailSubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 2}}) {
			t.Fatalf("anthropic wire-body hints = %+v", antBody)
		}
		gemBody := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIGoogleGemini, Metadata: meta,
			Body: []byte(`{"contents":[{"role":"user","parts":[{"text":"sum"},{"text":"u1"}]},{"role":"model","parts":[{"text":"a1"}]},{"role":"user","parts":[{"text":"tail"}]}]}`),
		})
		if gemBody == nil || !slices.Equal(gemBody.SummarySubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 0}}) || !slices.Equal(gemBody.DynamicTailSubBlocks, []telemetry.SubBlockRef{{MessageIndex: 2, PartIndex: 0}}) {
			t.Fatalf("gemini wire-body hints = %+v", gemBody)
		}
		oai := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIOpenAICompletions, Metadata: meta,
			Body: []byte(`{"messages":[{"role":"system","content":"s"},{"role":"user","content":"sum"},{"role":"user","content":"u1"},{"role":"user","content":"tail"}]}`),
		})
		if oai == nil || !slices.Equal(oai.SummaryIndexes, []int{1}) || !slices.Equal(oai.DynamicTailIndexes, []int{3}) {
			t.Fatalf("openai completions hints = %+v", oai)
		}
		resp := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIOpenAIResponses, Metadata: meta, Body: []byte(`{"input":[{},{},{},{},{},{}]}`),
		})
		if resp == nil || !slices.Equal(resp.SummaryIndexes, []int{0}) || !slices.Equal(resp.DynamicTailIndexes, []int{5}) {
			t.Fatalf("openai responses hints = %+v", resp)
		}

		multiSpans, _ := json.Marshal([]model.MessageLayerSpan{
			{Index: 0, Layer: 2, Role: model.RoleUser, BlockCount: 2},
			{Index: 1, Layer: 3, Role: model.RoleUser, BlockCount: 1},
			{Index: 2, Layer: 4, Role: model.RoleUser, BlockCount: 1},
			{Index: 3, Layer: 4, Role: model.RoleUser, BlockCount: 2},
		})
		multiMeta := map[string]string{model.MetadataKeyLayerMap: string(multiSpans)}
		antMulti := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIAnthropicMessages, Metadata: multiMeta,
			Body: []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"s1"},{"type":"text","text":"s2"},{"type":"text","text":"u1"},{"type":"text","text":"t1"},{"type":"text","text":"t2"},{"type":"text","text":"t3"}]}]}`),
		})
		if antMulti == nil ||
			!slices.Equal(antMulti.SummarySubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 0}, {MessageIndex: 0, PartIndex: 1}}) ||
			!slices.Equal(antMulti.DynamicTailSubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 3}, {MessageIndex: 0, PartIndex: 4}, {MessageIndex: 0, PartIndex: 5}}) {
			t.Fatalf("anthropic multi-block hints = %+v", antMulti)
		}
		gemMulti := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIGoogleGemini, Metadata: multiMeta,
			Body: []byte(`{"contents":[{"role":"user","parts":[{"text":"s1"},{"text":"s2"},{"text":"u1"}]},{"role":"user","parts":[{"text":"t1"},{"text":"t2"},{"text":"t3"}]}]}`),
		})
		if gemMulti == nil ||
			!slices.Equal(gemMulti.SummarySubBlocks, []telemetry.SubBlockRef{{MessageIndex: 0, PartIndex: 0}, {MessageIndex: 0, PartIndex: 1}}) ||
			!slices.Equal(gemMulti.DynamicTailSubBlocks, []telemetry.SubBlockRef{{MessageIndex: 1, PartIndex: 0}, {MessageIndex: 1, PartIndex: 1}, {MessageIndex: 1, PartIndex: 2}}) {
			t.Fatalf("gemini multi-block hints = %+v", gemMulti)
		}
		oaiMulti := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIOpenAICompletions, Metadata: multiMeta,
			Body: []byte(`{"messages":[{"role":"system"},{"role":"user"},{"role":"user"},{"role":"user"},{"role":"user"}]}`),
		})
		if oaiMulti == nil || !slices.Equal(oaiMulti.SummaryIndexes, []int{1}) || !slices.Equal(oaiMulti.DynamicTailIndexes, []int{3, 4}) {
			t.Fatalf("openai completions multi-span hints = %+v", oaiMulti)
		}
		respMulti := layerHintsFromWireEvent(model.WireRequestEvent{
			WireAPI: model.WireAPIOpenAIResponses, Metadata: multiMeta, Body: []byte(`{"input":[{},{},{},{}]}`),
		})
		if respMulti == nil || !slices.Equal(respMulti.SummaryIndexes, []int{0}) || !slices.Equal(respMulti.DynamicTailIndexes, []int{2, 3}) {
			t.Fatalf("openai responses multi-span hints = %+v", respMulti)
		}
	})
}
