package server_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/modules/workspace"
)

type tasksTestEnv struct {
	home    string
	store   *store.Store
	mgr     *workspace.Manager
	pm      *workspace.ProcessManager
	rt      *core.Runtime
	srv     *server.Server
	handler http.Handler
}

func newTasksTestEnv(t *testing.T) *tasksTestEnv {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	mgr, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewManager: %v", err)
	}
	pm, err := workspace.NewProcessManager(mgr, workspace.WithGracefulStopTimeout(300*time.Millisecond))
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewProcessManager: %v", err)
	}
	rt, err := core.New(
		core.WithHome(home),
		core.WithStore(st),
		workspace.ModuleOption(mgr),
		workspace.ProcessReaperOption(pm),
	)
	if err != nil {
		_ = pm.Close(context.Background())
		_ = st.Close()
		t.Fatalf("core.New: %v", err)
	}
	srv, err := server.New(rt, server.WithWorkspace(mgr), server.WithProcesses(pm))
	if err != nil {
		_ = rt.Close()
		_ = st.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Errorf("st.Close: %v", err)
		}
	})
	return &tasksTestEnv{
		home:    home,
		store:   st,
		mgr:     mgr,
		pm:      pm,
		rt:      rt,
		srv:     srv,
		handler: srv.Handler(),
	}
}

type taskDTO struct {
	TaskID      string               `json:"task_id"`
	Kind        string               `json:"kind"`
	SessionID   string               `json:"session_id"`
	RunID       string               `json:"run_id"`
	Command     string               `json:"command"`
	Cwd         string               `json:"cwd"`
	Status      workspace.TaskStatus `json:"status"`
	Daemon      bool                 `json:"daemon"`
	PID         int                  `json:"pid"`
	ExitCode    *int                 `json:"exit_code"`
	OutputBytes int64                `json:"output_bytes"`
	DurationMs  int64                `json:"duration_ms"`
	StartedAt   time.Time            `json:"started_at"`
	FinishedAt  *time.Time           `json:"finished_at"`
	Error       string               `json:"error"`
}

type sessionTasksDTO struct {
	SessionID string    `json:"session_id"`
	Tasks     []taskDTO `json:"tasks"`
}

type taskOutputDTO struct {
	TaskID     string               `json:"task_id"`
	Status     workspace.TaskStatus `json:"status"`
	Output     string               `json:"output"`
	Offset     int64                `json:"offset"`
	NextOffset int64                `json:"next_offset"`
	TotalBytes int64                `json:"total_bytes"`
	EOF        bool                 `json:"eof"`
	Truncated  bool                 `json:"truncated"`
}

type taskInputDTO struct {
	TaskID       string               `json:"task_id"`
	Status       workspace.TaskStatus `json:"status"`
	BytesWritten int                  `json:"bytes_written"`
}

func serverLongRunningCmd() string {
	if runtime.GOOS == "windows" {
		return "ping -n 30 127.0.0.1 >nul"
	}
	return "sleep 30"
}

func serverEchoLineCmd() string {
	if runtime.GOOS == "windows" {
		return `cmd /d /v:on /c "echo READY& for /l %i in (1,0,2) do @(set line=& set /p line=& if errorlevel 1 (exit /b 0) else echo GOT:!line!)"`
	}
	return `printf 'READY\n'; while IFS= read -r line; do printf 'GOT:%s\n' "$line"; done`
}

func TestServerProcessesOptionValidationAndUnmounted404(t *testing.T) {
	t.Parallel()

	rt, err := core.New(core.WithHome(t.TempDir()))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := server.New(rt, server.WithProcesses(nil)); !errors.Is(err, core.ErrInvalidConfig) {
		t.Fatalf("server.New(WithProcesses(nil)) = %v, want core.ErrInvalidConfig", err)
	}

	srv, err := server.New(rt)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	h := srv.Handler()

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/sessions/sess_1/tasks", nil},
		{http.MethodGet, "/api/tasks/tsk_1", nil},
		{http.MethodGet, "/api/tasks/tsk_1/output", nil},
		{http.MethodPost, "/api/tasks/tsk_1/input", map[string]any{"data": "hi"}},
		{http.MethodPost, "/api/tasks/tsk_1/stop", map[string]any{}},
	} {
		rec := doWorkspaceReq(t, h, tc.method, tc.path, tc.body)
		assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)
	}
}

func TestServerTasksHTTPRoutesLifecycleAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newTasksTestEnv(t)
	sess, err := env.store.CreateSession(ctx, store.Session{Title: "TasksSess"})
	if err != nil {
		t.Fatal(err)
	}

	// Nonexistent session returns 404.
	rec := doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/sess_missing/tasks", nil)
	assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)

	// Empty session returns 200 with tasks=[].
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/tasks", nil)
	emptyList := decodeBody[sessionTasksDTO](t, rec, http.StatusOK)
	if emptyList.SessionID != sess.ID || emptyList.Tasks == nil || len(emptyList.Tasks) != 0 {
		t.Fatalf("empty tasks list = %+v", emptyList)
	}

	// Start one completed command and one running interactive command.
	doneCmd := "echo finished-ok"
	doneRes, err := env.pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		Command:           doneCmd,
		ForegroundTimeout: 5 * time.Second,
	})
	if err != nil || doneRes.Status != workspace.TaskStatusExited {
		t.Fatalf("finished RunCommand = (%+v, %v)", doneRes, err)
	}

	bgRes, err := env.pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		Command:           serverEchoLineCmd(),
		ForegroundTimeout: 100 * time.Millisecond,
	})
	if err != nil || !bgRes.Backgrounded || bgRes.Status != workspace.TaskStatusRunning {
		t.Fatalf("background RunCommand = (%+v, %v)", bgRes, err)
	}

	// 1. GET /api/sessions/{id}/tasks defaults to running-only; include_finished=true returns both.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/tasks", nil)
	runningOnly := decodeBody[sessionTasksDTO](t, rec, http.StatusOK)
	if len(runningOnly.Tasks) != 1 || runningOnly.Tasks[0].TaskID != bgRes.TaskID || runningOnly.Tasks[0].Kind != "bash" {
		t.Fatalf("running-only tasks = %+v, want [%s]", runningOnly.Tasks, bgRes.TaskID)
	}

	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/sessions/"+sess.ID+"/tasks?include_finished=true", nil)
	allTasks := decodeBody[sessionTasksDTO](t, rec, http.StatusOK)
	if len(allTasks.Tasks) != 2 {
		t.Fatalf("include_finished=true tasks len = %d, want 2 (%+v)", len(allTasks.Tasks), allTasks.Tasks)
	}

	// 2. GET /api/tasks/{task_id}.
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/tasks/"+bgRes.TaskID, nil)
	snap := decodeBody[taskDTO](t, rec, http.StatusOK)
	if snap.TaskID != bgRes.TaskID || snap.Status != workspace.TaskStatusRunning || snap.SessionID != sess.ID {
		t.Fatalf("GET /api/tasks/{id} = %+v", snap)
	}
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/tasks/tsk_unknown", nil)
	assertWorkspaceError(t, rec, http.StatusNotFound, server.ErrCodeNotFound)

	// 3. POST /api/tasks/{task_id}/input & GET /api/tasks/{task_id}/output incremental reads.
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/tasks/"+bgRes.TaskID+"/input", map[string]any{
		"data": "hello-stdin",
	})
	inResp := decodeBody[taskInputDTO](t, rec, http.StatusOK)
	if inResp.TaskID != bgRes.TaskID || inResp.BytesWritten != len("hello-stdin\n") {
		t.Fatalf("POST /tasks/{id}/input = %+v", inResp)
	}

	var combined strings.Builder
	var nextOffset int64
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/tasks/"+bgRes.TaskID+"/output?offset="+strconv.FormatInt(nextOffset, 10)+"&limit_bytes=64", nil)
		out := decodeBody[taskOutputDTO](t, rec, http.StatusOK)
		combined.WriteString(out.Output)
		nextOffset = out.NextOffset
		if strings.Contains(combined.String(), "GOT:hello-stdin") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(combined.String(), "GOT:hello-stdin") {
		t.Fatalf("incremental task output = %q, want GOT:hello-stdin", combined.String())
	}

	// Input to already-finished task returns 409 task_not_running.
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/tasks/"+doneRes.TaskID+"/input", map[string]any{
		"data": "late",
	})
	assertWorkspaceError(t, rec, http.StatusConflict, server.ErrCodeTaskNotRunning)

	// 4. POST /api/tasks/{task_id}/stop terminates running task and is idempotent on repeat.
	reqStop := httptest.NewRequest(http.MethodPost, "/api/tasks/"+bgRes.TaskID+"/stop", http.NoBody)
	recStop := httptest.NewRecorder()
	env.handler.ServeHTTP(recStop, reqStop)
	stopped := decodeBody[taskDTO](t, recStop, http.StatusOK)
	if stopped.Status != workspace.TaskStatusStopped || stopped.FinishedAt == nil {
		t.Fatalf("POST /tasks/{id}/stop = %+v, want stopped", stopped)
	}
	rec = doWorkspaceReq(t, env.handler, http.MethodPost, "/api/tasks/"+bgRes.TaskID+"/stop", map[string]any{})
	stoppedAgain := decodeBody[taskDTO](t, rec, http.StatusOK)
	if stoppedAgain.Status != workspace.TaskStatusStopped {
		t.Fatalf("idempotent stop = %+v, want stopped", stoppedAgain)
	}

	// 5. Query & JSON body validation checks.
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/sessions/" + sess.ID + "/tasks?include_finished=bad", nil},
		{http.MethodGet, "/api/tasks/" + doneRes.TaskID + "/output?offset=-1", nil},
		{http.MethodGet, "/api/tasks/" + doneRes.TaskID + "/output?offset=abc", nil},
		{http.MethodGet, "/api/tasks/" + doneRes.TaskID + "/output?limit_bytes=0", nil},
		{http.MethodGet, "/api/tasks/" + doneRes.TaskID + "/output?limit_bytes=99999999", nil},
		{http.MethodPost, "/api/tasks/" + doneRes.TaskID + "/input", map[string]any{}},
		{http.MethodPost, "/api/tasks/" + doneRes.TaskID + "/input", map[string]any{"data": nil}},
		{http.MethodPost, "/api/tasks/" + doneRes.TaskID + "/input", map[string]any{"data": "x", "append_newline": nil}},
		{http.MethodPost, "/api/tasks/" + doneRes.TaskID + "/input", map[string]any{"data": "", "append_newline": false}},
		{http.MethodPost, "/api/tasks/" + doneRes.TaskID + "/input", map[string]any{"data": "x", "extra": true}},
		{http.MethodPost, "/api/tasks/" + doneRes.TaskID + "/stop", map[string]any{"extra": true}},
	} {
		rec := doWorkspaceReq(t, env.handler, tc.method, tc.path, tc.body)
		assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
	}

	// Closed runtime returns 503 runtime_closed.
	if err := env.rt.Close(); err != nil {
		t.Fatal(err)
	}
	rec = doWorkspaceReq(t, env.handler, http.MethodGet, "/api/tasks/"+doneRes.TaskID, nil)
	assertWorkspaceError(t, rec, http.StatusServiceUnavailable, server.ErrCodeRuntimeClosed)
}

func TestServerSessionArchiveAndDeleteReapSessionProcesses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newTasksTestEnv(t)
	sessA, err := env.store.CreateSession(ctx, store.Session{Title: "SessA"})
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := env.store.CreateSession(ctx, store.Session{Title: "SessB"})
	if err != nil {
		t.Fatal(err)
	}

	// Start both a non-daemon and a daemon task in SessA, and a daemon task in SessB.
	nonDaemonA, err := env.pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sessA.ID,
		Command:           serverLongRunningCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
	})
	if err != nil || !nonDaemonA.Backgrounded {
		t.Fatalf("start nonDaemonA = (%+v, %v)", nonDaemonA, err)
	}
	daemonA, err := env.pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sessA.ID,
		Command:           serverLongRunningCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
		Daemon:            true,
	})
	if err != nil || !daemonA.Backgrounded {
		t.Fatalf("start daemonA = (%+v, %v)", daemonA, err)
	}
	daemonB, err := env.pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sessB.ID,
		Command:           serverLongRunningCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
		Daemon:            true,
	})
	if err != nil || !daemonB.Backgrounded {
		t.Fatalf("start daemonB = (%+v, %v)", daemonB, err)
	}

	// Archiving SessA via PATCH must reap BOTH nonDaemonA and daemonA while leaving daemonB running.
	rec := doWorkspaceReq(t, env.handler, http.MethodPatch, "/api/sessions/"+sessA.ID, map[string]any{
		"version":  sessA.Version,
		"archived": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH archive SessA status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	for _, id := range []string{nonDaemonA.TaskID, daemonA.TaskID} {
		snap, err := env.pm.GetTask(id)
		if err != nil {
			t.Fatalf("GetTask(%s): %v", id, err)
		}
		if snap.Status != workspace.TaskStatusStopped {
			t.Fatalf("SessA task %s status = %q after archive, want stopped", id, snap.Status)
		}
	}
	snapB, err := env.pm.GetTask(daemonB.TaskID)
	if err != nil || snapB.Status != workspace.TaskStatusRunning {
		t.Fatalf("SessB daemon status = (%+v, %v), want still running", snapB, err)
	}

	// Deleting SessB must also reap daemonB.
	rec = doWorkspaceReq(t, env.handler, http.MethodDelete, "/api/sessions/"+sessB.ID, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE SessB status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	snapB, err = env.pm.GetTask(daemonB.TaskID)
	if err != nil || snapB.Status != workspace.TaskStatusStopped {
		t.Fatalf("SessB daemon after DELETE = (%+v, %v), want stopped", snapB, err)
	}
}

func TestServerTasksEmptyQueryValuesRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	env := newTasksTestEnv(t)
	sess, err := env.store.CreateSession(ctx, store.Session{Title: "TaskQuerySess"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := env.pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		Command:           serverLongRunningCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
	})
	if err != nil || !res.Backgrounded {
		t.Fatalf("start task = (%+v, %v)", res, err)
	}

	cases := []struct {
		path  string
		field string
	}{
		{"/api/sessions/" + sess.ID + "/tasks?include_finished", "include_finished"},
		{"/api/sessions/" + sess.ID + "/tasks?include_finished=", "include_finished"},
		{"/api/tasks/" + res.TaskID + "/output?offset=&limit_bytes=", "offset"},
		{"/api/tasks/" + res.TaskID + "/output?offset=", "offset"},
		{"/api/tasks/" + res.TaskID + "/output?limit_bytes=", "limit_bytes"},
	}
	for _, tc := range cases {
		rec := doWorkspaceReq(t, env.handler, http.MethodGet, tc.path, nil)
		errEnv := assertWorkspaceError(t, rec, http.StatusBadRequest, server.ErrCodeInvalidInput)
		if got := errEnv.Error.Details["field"]; got != tc.field {
			t.Fatalf("GET %s details.field = %v, want %q", tc.path, got, tc.field)
		}
	}
}

type tasksBlockingProvider struct {
	entered  chan struct{}
	canceled chan struct{}
	calls    *atomic.Int32
}

func (p *tasksBlockingProvider) Name() string { return "replay" }

func (p *tasksBlockingProvider) Stream(ctx context.Context, _ *model.GenerateRequest) (<-chan model.StreamEvent, error) {
	if p.calls.Add(1) == 1 {
		close(p.entered)
	}
	ch := make(chan model.StreamEvent)
	go func() {
		defer close(ch)
		<-ctx.Done()
		close(p.canceled)
	}()
	return ch, nil
}

func TestServerDeleteSessionAbortsActiveRunAndReapsTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	mgr, err := workspace.NewManager(st, workspace.WithScratchRoot(filepath.Join(home, "scratch")))
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewManager: %v", err)
	}
	pm, err := workspace.NewProcessManager(mgr, workspace.WithGracefulStopTimeout(250*time.Millisecond))
	if err != nil {
		_ = st.Close()
		t.Fatalf("workspace.NewProcessManager: %v", err)
	}

	runEntered := make(chan struct{})
	runCanceled := make(chan struct{})
	var callCount atomic.Int32
	prov := &tasksBlockingProvider{
		entered:  runEntered,
		canceled: runCanceled,
		calls:    &callCount,
	}

	rt, err := core.New(
		core.WithHome(home),
		core.WithStore(st),
		core.WithDefaultModel("replay/r1"),
		core.WithProvider("replay", prov),
		core.WithWorkerCount(1),
		core.WithPollInterval(10*time.Millisecond),
		workspace.ModuleOption(mgr),
		workspace.ProcessReaperOption(pm),
	)
	if err != nil {
		_ = pm.Close(ctx)
		_ = st.Close()
		t.Fatalf("core.New: %v", err)
	}
	if err := rt.Models().UpsertProvider("replay", testkit.ProviderCfg(
		"Replay", model.WireAPIOpenAICompletions, "http://replay.local/v1", testkit.ModelCfg("r1"),
	)); err != nil {
		_ = rt.Close()
		_ = st.Close()
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		_ = rt.Close()
		_ = st.Close()
		t.Fatal(err)
	}
	srv, err := server.New(rt, server.WithWorkspace(mgr), server.WithProcesses(pm))
	if err != nil {
		_ = rt.Close()
		_ = st.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("rt.Close: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Errorf("st.Close: %v", err)
		}
	})

	sess, err := st.CreateSession(ctx, store.Session{Title: "DeleteActiveRun", ActiveModel: "replay/r1"})
	if err != nil {
		t.Fatal(err)
	}
	bgTask, err := pm.RunCommand(ctx, workspace.CommandRequest{
		SessionID:         sess.ID,
		Command:           serverLongRunningCmd(),
		ForegroundTimeout: 80 * time.Millisecond,
		Daemon:            true,
	})
	if err != nil || !bgTask.Backgrounded {
		t.Fatalf("start bgTask = (%+v, %v)", bgTask, err)
	}

	if _, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: "req-delete-active-run",
		SessionID:      sess.ID,
		Text:           "stay blocked until session deleted",
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-runEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active Run to enter provider")
	}

	rec := doWorkspaceReq(t, srv.Handler(), http.MethodDelete, "/api/sessions/"+sess.ID, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE active session status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}

	select {
	case <-runCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("active Run context was not canceled after DELETE /api/sessions/{id}")
	}
	if calls := callCount.Load(); calls != 1 {
		t.Fatalf("provider call count = %d, want 1 (Run should not advance after DELETE)", calls)
	}

	snap, err := pm.GetTask(bgTask.TaskID)
	if err != nil || snap.Status != workspace.TaskStatusStopped {
		t.Fatalf("task after DELETE active session = (%+v, %v), want stopped", snap, err)
	}
}
