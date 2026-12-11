package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/cli"
	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

type lsProjectJSON struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	RepoRef   string    `json:"repo_ref"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type lsRunJSON struct {
	ID           string           `json:"id"`
	Status       store.RunStatus  `json:"status"`
	CurrentStep  int              `json:"current_step"`
	StopReason   model.StopReason `json:"stop_reason"`
	ErrorMessage string           `json:"error_message"`
	StartedAt    *time.Time       `json:"started_at"`
	FinishedAt   *time.Time       `json:"finished_at"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

type lsSessionJSON struct {
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	Title       string     `json:"title"`
	ActiveModel string     `json:"active_model"`
	State       string     `json:"state"`
	Paused      bool       `json:"paused"`
	ArchivedAt  *time.Time `json:"archived_at"`
	LastRun     *lsRunJSON `json:"last_run"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

type lsFixture struct {
	home                                         string
	projAlpha, projBeta                          store.Project
	sessActive, sessPaused, sessArchived, orphan store.Session
	runLatest, runFailed                         store.Run
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("boom write") }

func runCLI(ctx context.Context, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	return cli.Run(ctx, args, &stdout, &stderr), stdout.String(), stderr.String()
}

func runCLIOK(t *testing.T, args ...string) string {
	t.Helper()
	code, out, errOut := runCLI(context.Background(), args...)
	if code != 0 || errOut != "" {
		t.Fatalf("Run(%v) = code %d, stderr=%q", args, code, errOut)
	}
	return out
}

func decodeJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("unmarshal json failed: %v\nraw=%s", err, raw)
	}
	return out
}

func assertSubstrings(t *testing.T, out string, want, deny []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(out, s) {
			t.Fatalf("output missing %q:\n%s", s, out)
		}
	}
	for _, s := range deny {
		if strings.Contains(out, s) {
			t.Fatalf("output unexpectedly contained %q:\n%s", s, out)
		}
	}
}

func seedRun(t *testing.T, st *store.Store, id, sessionID string, status store.RunStatus, reason model.StopReason, errMsg string, step int) store.Run {
	t.Helper()
	ctx := context.Background()
	r, err := st.CreateRun(ctx, store.Run{ID: id, SessionID: sessionID, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatalf("CreateRun(%s): %v", id, err)
	}
	r, err = st.TransitionRunStatus(ctx, store.TransitionRunParams{
		RunID: r.ID, ExpectedEpoch: r.Epoch, ToStatus: status, StopReason: reason, ErrorMessage: errMsg, CurrentStep: &step,
	})
	if err != nil {
		t.Fatalf("TransitionRunStatus(%s): %v", id, err)
	}
	return r
}

func seedLSFixture(t *testing.T) lsFixture {
	t.Helper()

	home := filepath.Join(t.TempDir(), "eri-home")
	rt, err := core.New(core.WithHome(home))
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() {
		if closeErr := rt.Close(); closeErr != nil {
			t.Fatalf("rt.Close: %v", closeErr)
		}
	}()

	ctx := context.Background()
	st := rt.Store()
	mustProject := func(p store.Project) store.Project {
		out, err := st.CreateProject(ctx, p)
		if err != nil {
			t.Fatalf("CreateProject(%s): %v", p.Name, err)
		}
		return out
	}
	mustSession := func(s store.Session) store.Session {
		out, err := st.CreateSession(ctx, s)
		if err != nil {
			t.Fatalf("CreateSession(%s): %v", s.ID, err)
		}
		return out
	}

	projAlpha := mustProject(store.Project{ID: "prj_000000000000000000000001", Name: "Alpha", RepoRef: "github.com/wax0629/eri"})
	projBeta := mustProject(store.Project{ID: "prj_000000000000000000000002", Name: "Beta"})

	archivedAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sessActive := mustSession(store.Session{ID: "ses_000000000000000000000001", ProjectID: projAlpha.ID, Title: "Fix auth race", ActiveModel: "openai/gpt-5"})
	sessPaused := mustSession(store.Session{ID: "ses_000000000000000000000002", ProjectID: projAlpha.ID, Title: "Paused investigation", ActiveModel: "anthropic/claude-sonnet-4-5", Paused: true})
	sessArchived := mustSession(store.Session{ID: "ses_000000000000000000000003", ProjectID: projBeta.ID, Title: "Legacy archived", ActiveModel: "google/gemini-2.5-pro", Paused: true, ArchivedAt: &archivedAt})
	sessOrphan := mustSession(store.Session{ID: "ses_000000000000000000000004", Title: "Scratch\tnotes\nline2"})

	// Two runs on sessActive ensure ls selects the latest run rather than the first.
	_ = seedRun(t, st, "run_000000000000000000000001", sessActive.ID, store.RunStatusAborted, model.StopReasonAborted, "", 0)
	runLatest := seedRun(t, st, "run_000000000000000000000002", sessActive.ID, store.RunStatusCompleted, model.StopReasonStop, "", 2)
	runFailed := seedRun(t, st, "run_000000000000000000000003", sessPaused.ID, store.RunStatusFailed, model.StopReasonError, "upstream timeout", 1)

	return lsFixture{
		home: home, projAlpha: projAlpha, projBeta: projBeta,
		sessActive: sessActive, sessPaused: sessPaused, sessArchived: sessArchived, orphan: sessOrphan,
		runLatest: runLatest, runFailed: runFailed,
	}
}

func TestRunLSEmptyHome(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		wantOut string
	}{
		{name: "default sessions text", args: []string{"ls"}, wantOut: "No sessions found."},
		{name: "explicit sessions text", args: []string{"ls", "sessions"}, wantOut: "No sessions found."},
		{name: "sessions json empty array", args: []string{"ls", "--json"}, wantOut: "[]"},
		{name: "projects text", args: []string{"ls", "projects"}, wantOut: "No projects found."},
		{name: "projects json empty array", args: []string{"ls", "projects", "--json"}, wantOut: "[]"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := filepath.Join(t.TempDir(), "empty-home")
			args := append(append([]string(nil), tc.args...), "--home", home)
			if got := strings.TrimSpace(runCLIOK(t, args...)); got != tc.wantOut {
				t.Fatalf("stdout = %q, want %q", got, tc.wantOut)
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected ls on uninitialized home to leave disk untouched, stat(%q) err = %v", home, err)
			}
		})
	}

	t.Run("existing empty dir without state.db creates no files", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		if got := strings.TrimSpace(runCLIOK(t, "ls", "--home", home, "--json")); got != "[]" {
			t.Fatalf("stdout = %q, want []", got)
		}
		entries, err := os.ReadDir(home)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", home, err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected no files created in empty home, got %d entries", len(entries))
		}
	})
}

func TestRunLSDoesNotTouchConfigFiles(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sess, err := st.CreateSession(context.Background(), store.Session{ID: "ses_000000000000000000000010", Title: "DB only"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	items := decodeJSON[[]lsSessionJSON](t, runCLIOK(t, "ls", "--home", home, "--json"))
	if len(items) != 1 || items[0].ID != sess.ID {
		t.Fatalf("unexpected sessions without config files: %+v", items)
	}
	for _, name := range []string{"models.json", "auth.json"} {
		if _, err := os.Stat(filepath.Join(home, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ls not to create %s, stat err = %v", name, err)
		}
	}

	// Malformed config files must not block read-only ls queries or get overwritten.
	modelsPath := filepath.Join(home, "models.json")
	authPath := filepath.Join(home, "auth.json")
	if err := os.WriteFile(modelsPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write models.json: %v", err)
	}
	if err := os.WriteFile(authPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	items = decodeJSON[[]lsSessionJSON](t, runCLIOK(t, "ls", "--home", home, "--json"))
	if len(items) != 1 || items[0].ID != sess.ID {
		t.Fatalf("unexpected sessions with corrupt config files: %+v", items)
	}
	for _, path := range []string{modelsPath, authPath} {
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != "{corrupt" {
			t.Fatalf("expected %s untouched, got %q (err=%v)", path, string(raw), err)
		}
	}
}

func TestRunLSSelectsLatestRunByParsedCreatedAt(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	sessFrac, err := st.CreateSession(ctx, store.Session{ID: "ses_000000000000000000000021", Title: "Same-second fraction"})
	if err != nil {
		t.Fatalf("CreateSession(frac): %v", err)
	}
	sessWhole, err := st.CreateSession(ctx, store.Session{ID: "ses_000000000000000000000022", Title: "Whole vs fractional second"})
	if err != nil {
		t.Fatalf("CreateSession(whole): %v", err)
	}
	sessTie, err := st.CreateSession(ctx, store.Session{ID: "ses_000000000000000000000023", Title: "Identical timestamp tie"})
	if err != nil {
		t.Fatalf("CreateSession(tie): %v", err)
	}

	rFracOld := seedRun(t, st, "run_000000000000000000000011", sessFrac.ID, store.RunStatusFailed, model.StopReasonError, "old", 1)
	rFracNew := seedRun(t, st, "run_000000000000000000000012", sessFrac.ID, store.RunStatusCompleted, model.StopReasonStop, "", 3)
	rWholeOld := seedRun(t, st, "run_000000000000000000000013", sessWhole.ID, store.RunStatusAborted, model.StopReasonAborted, "", 1)
	rWholeNew := seedRun(t, st, "run_000000000000000000000014", sessWhole.ID, store.RunStatusCompleted, model.StopReasonStop, "", 4)
	rTieLow := seedRun(t, st, "run_000000000000000000000015", sessTie.ID, store.RunStatusAborted, model.StopReasonAborted, "", 1)
	rTieHigh := seedRun(t, st, "run_000000000000000000000016", sessTie.ID, store.RunStatusCompleted, model.StopReasonStop, "", 5)

	// Reproduce RFC3339Nano TEXT ordering inversions (.51Z < .5Z and .1Z < 00Z).
	updates := []struct {
		id string
		ts string
	}{
		{rFracOld.ID, "2026-12-11T01:00:00.5Z"},
		{rFracNew.ID, "2026-12-11T01:00:00.51Z"},
		{rWholeOld.ID, "2026-12-11T02:00:00Z"},
		{rWholeNew.ID, "2026-12-11T02:00:00.1Z"},
		{rTieLow.ID, "2026-12-11T03:00:00.25Z"},
		{rTieHigh.ID, "2026-12-11T03:00:00.25Z"},
	}
	for _, u := range updates {
		if _, err := st.DB().ExecContext(ctx, `UPDATE runs SET created_at = ? WHERE id = ?`, u.ts, u.id); err != nil {
			t.Fatalf("update created_at(%s): %v", u.id, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	items := decodeJSON[[]lsSessionJSON](t, runCLIOK(t, "ls", "--home", home, "--json"))
	byID := make(map[string]lsSessionJSON, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	if got := byID[sessFrac.ID].LastRun; got == nil || got.ID != rFracNew.ID || got.CurrentStep != 3 {
		t.Fatalf("fraction ordering picked %+v, want %s (step=3)", got, rFracNew.ID)
	}
	if got := byID[sessWhole.ID].LastRun; got == nil || got.ID != rWholeNew.ID || got.CurrentStep != 4 {
		t.Fatalf("whole-second ordering picked %+v, want %s (step=4)", got, rWholeNew.ID)
	}
	if got := byID[sessTie.ID].LastRun; got == nil || got.ID != rTieHigh.ID || got.CurrentStep != 5 {
		t.Fatalf("equal-timestamp tie-break picked %+v, want %s (step=5)", got, rTieHigh.ID)
	}
}

func TestRunLSSessionsTableAndFilters(t *testing.T) {
	t.Parallel()

	fx := seedLSFixture(t)
	tests := []struct {
		name     string
		args     []string
		wantRows int
		want     []string
		deny     []string
	}{
		{
			name:     "default hides archived and shows latest run",
			args:     []string{"ls", "--home", fx.home},
			wantRows: 4,
			want: []string{
				"ID", "TITLE", "PROJECT", "MODEL", "STATE", "LAST_RUN", "UPDATED_AT",
				fx.sessActive.ID, "Fix auth race", fx.projAlpha.ID, "openai/gpt-5", "active", "completed(step=2)",
				fx.sessPaused.ID, "Paused investigation", "paused", "failed(step=1)",
				fx.orphan.ID, "Scratch notes line2",
			},
			deny: []string{fx.sessArchived.ID, "aborted(step=0)"},
		},
		{
			name:     "all includes archived with archived precedence over paused",
			args:     []string{"ls", "sessions", "--home", fx.home, "--all"},
			wantRows: 5,
			want:     []string{fx.sessActive.ID, fx.sessPaused.ID, fx.orphan.ID, fx.sessArchived.ID, "Legacy archived", fx.projBeta.ID, "archived"},
		},
		{
			name:     "project filter restricts sessions",
			args:     []string{"ls", "--home", fx.home, "--project", fx.projAlpha.ID},
			wantRows: 3,
			want:     []string{fx.sessActive.ID, fx.sessPaused.ID},
			deny:     []string{fx.sessArchived.ID, fx.orphan.ID},
		},
		{
			name:     "project filter with all shows archived in project",
			args:     []string{"ls", "--home", fx.home, "--project", fx.projBeta.ID, "--all"},
			wantRows: 2,
			want:     []string{fx.sessArchived.ID, "archived"},
			deny:     []string{fx.sessActive.ID, fx.sessPaused.ID, fx.orphan.ID},
		},
		{
			name:     "unknown project returns empty notice",
			args:     []string{"ls", "--home", fx.home, "--project", "prj_000000000000000000000099"},
			wantRows: 1,
			want:     []string{"No sessions found."},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := runCLIOK(t, tc.args...)
			if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != tc.wantRows {
				t.Fatalf("line count = %d, want %d:\n%s", len(lines), tc.wantRows, out)
			}
			assertSubstrings(t, out, tc.want, tc.deny)
		})
	}
}

func TestRunLSSessionsJSON(t *testing.T) {
	t.Parallel()

	fx := seedLSFixture(t)
	items := decodeJSON[[]lsSessionJSON](t, runCLIOK(t, "ls", "--home", fx.home, "--all", "--json"))
	if len(items) != 4 {
		t.Fatalf("got %d sessions, want 4", len(items))
	}
	byID := make(map[string]lsSessionJSON, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}

	active := byID[fx.sessActive.ID]
	if active.State != "active" || active.Paused || active.ArchivedAt != nil || active.LastRun == nil ||
		active.LastRun.ID != fx.runLatest.ID || active.LastRun.Status != store.RunStatusCompleted ||
		active.LastRun.CurrentStep != 2 || active.LastRun.StopReason != model.StopReasonStop || active.LastRun.FinishedAt == nil {
		t.Fatalf("unexpected active session: %+v (last_run=%+v)", active, active.LastRun)
	}
	paused := byID[fx.sessPaused.ID]
	if paused.State != "paused" || !paused.Paused || paused.LastRun == nil ||
		paused.LastRun.ID != fx.runFailed.ID || paused.LastRun.ErrorMessage != "upstream timeout" {
		t.Fatalf("unexpected paused session: %+v", paused)
	}
	archived := byID[fx.sessArchived.ID]
	if archived.State != "archived" || !archived.Paused || archived.ArchivedAt == nil || archived.LastRun != nil {
		t.Fatalf("unexpected archived session: %+v", archived)
	}
	orphan := byID[fx.orphan.ID]
	if orphan.Title != fx.orphan.Title || orphan.ProjectID != "" || orphan.LastRun != nil {
		t.Fatalf("expected lossless title and empty project/run on orphan: %+v", orphan)
	}
}

func TestRunLSProjectsTableAndJSON(t *testing.T) {
	t.Parallel()

	fx := seedLSFixture(t)
	assertSubstrings(t, runCLIOK(t, "ls", "projects", "--home", fx.home),
		[]string{"ID", "NAME", "REPO_REF", "CREATED_AT", fx.projAlpha.ID, "Alpha", "github.com/wax0629/eri", fx.projBeta.ID, "Beta", "-"}, nil)

	items := decodeJSON[[]lsProjectJSON](t, runCLIOK(t, "ls", "projects", "--home", fx.home, "--json"))
	if len(items) != 2 || items[0].ID != fx.projAlpha.ID || items[0].RepoRef != fx.projAlpha.RepoRef || items[0].CreatedAt.IsZero() ||
		items[1].ID != fx.projBeta.ID || items[1].RepoRef != "" {
		t.Fatalf("unexpected projects json: %+v", items)
	}
}

func TestRunLSFlagOrderingAndInterleaving(t *testing.T) {
	t.Parallel()

	fx := seedLSFixture(t)
	tests := []struct {
		name      string
		args      []string
		wantCount int
		projects  bool
	}{
		{name: "target then flags", args: []string{"ls", "projects", "--home", fx.home, "--json"}, wantCount: 2, projects: true},
		{name: "flags then target", args: []string{"ls", "--json", "--home", fx.home, "projects"}, wantCount: 2, projects: true},
		{name: "interleaved flags around target", args: []string{"ls", "--home", fx.home, "projects", "--json"}, wantCount: 2, projects: true},
		{name: "equals syntax interleaved", args: []string{"ls", "--home=" + fx.home, "--project=" + fx.projAlpha.ID, "sessions", "--json"}, wantCount: 2},
		{name: "flag value named projects is not target", args: []string{"ls", "--home", fx.home, "--project", "projects", "--json"}, wantCount: 0},
		{name: "double dash before projects target", args: []string{"ls", "--home", fx.home, "--json", "--", "projects"}, wantCount: 2, projects: true},
		{name: "home accepts dash-prefixed path", args: []string{"ls", "--home", "-eri-nonexistent-dash-home", "--json"}, wantCount: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := runCLIOK(t, tc.args...)
			if tc.projects {
				if got := decodeJSON[[]lsProjectJSON](t, out); len(got) != tc.wantCount {
					t.Fatalf("got %d projects, want %d", len(got), tc.wantCount)
				}
				return
			}
			if got := decodeJSON[[]lsSessionJSON](t, out); len(got) != tc.wantCount {
				t.Fatalf("got %d sessions, want %d", len(got), tc.wantCount)
			}
		})
	}
}

func TestRunLSArgsValidationAndHelp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{name: "help flag", args: []string{"ls", "--help"}, wantCode: 0, wantOut: "Usage:"},
		{name: "help after target", args: []string{"ls", "projects", "-h"}, wantCode: 0, wantOut: "eri ls projects"},
		{name: "unknown target", args: []string{"ls", "bogus"}, wantCode: 2, wantErr: "unknown ls target"},
		{name: "extra positional arg", args: []string{"ls", "sessions", "extra"}, wantCode: 2, wantErr: "expected at most one target"},
		{name: "unknown flag", args: []string{"ls", "--nope"}, wantCode: 2, wantErr: "flag provided but not defined"},
		{name: "projects rejects all", args: []string{"ls", "projects", "--all"}, wantCode: 2, wantErr: "flag --all is only supported for sessions"},
		{name: "projects rejects all false", args: []string{"ls", "--all=false", "projects"}, wantCode: 2, wantErr: "flag --all is only supported for sessions"},
		{name: "projects rejects project", args: []string{"ls", "projects", "--project", "prj_1"}, wantCode: 2, wantErr: "flag --project is only supported for sessions"},
		{name: "missing project flag value", args: []string{"ls", "--project"}, wantCode: 2, wantErr: "flag needs an argument"},
		{name: "project flag does not consume following flag", args: []string{"ls", "--project", "--json"}, wantCode: 2, wantErr: "flag needs an argument"},
		{name: "project flag does not consume help flag", args: []string{"ls", "--project", "-h"}, wantCode: 2, wantErr: "flag needs an argument"},
		{name: "project flag does not consume double dash", args: []string{"ls", "--project", "--"}, wantCode: 2, wantErr: "flag needs an argument"},
		{name: "empty project flag value", args: []string{"ls", "--project", "   "}, wantCode: 2, wantErr: "non-empty project ID"},
		{name: "empty home flag value", args: []string{"ls", "--home", ""}, wantCode: 2, wantErr: "non-empty directory path"},
		{name: "whitespace home flag value on projects", args: []string{"ls", "projects", "--home", "   "}, wantCode: 2, wantErr: "non-empty directory path"},
		{name: "flag-like arg after double dash", args: []string{"ls", "--", "--json"}, wantCode: 2, wantErr: "unknown ls target"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, out, errOut := runCLI(context.Background(), tc.args...)
			if code != tc.wantCode {
				t.Fatalf("Run(%v) code = %d, want %d (stdout=%q stderr=%q)", tc.args, code, tc.wantCode, out, errOut)
			}
			if tc.wantOut != "" {
				assertSubstrings(t, out, []string{tc.wantOut}, nil)
			}
			if tc.wantErr != "" {
				assertSubstrings(t, errOut, []string{tc.wantErr}, nil)
			}
		})
	}
}

func TestRunLSErrorPaths(t *testing.T) {
	t.Parallel()

	fx := seedLSFixture(t)
	fileHome := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileHome, []byte("x"), 0o600); err != nil {
		t.Fatalf("write fileHome: %v", err)
	}
	if code, _, errOut := runCLI(context.Background(), "ls", "--home", fileHome); code != 1 || !strings.Contains(errOut, "open runtime store failed") {
		t.Fatalf("invalid home: code=%d stderr=%q", code, errOut)
	}

	dirDBHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirDBHome, "state.db"), 0o700); err != nil {
		t.Fatalf("mkdir state.db: %v", err)
	}
	if code, _, errOut := runCLI(context.Background(), "ls", "--home", dirDBHome); code != 1 || !strings.Contains(errOut, "open runtime store failed") {
		t.Fatalf("directory state.db: code=%d stderr=%q", code, errOut)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if code, _, errOut := runCLI(canceledCtx, "ls", "--home", fx.home); code != 1 || !strings.Contains(errOut, "list sessions failed") {
		t.Fatalf("canceled sessions: code=%d stderr=%q", code, errOut)
	}
	if code, _, errOut := runCLI(canceledCtx, "ls", "projects", "--home", fx.home); code != 1 || !strings.Contains(errOut, "list projects failed") {
		t.Fatalf("canceled projects: code=%d stderr=%q", code, errOut)
	}

	for _, args := range [][]string{{"ls", "--home", fx.home}, {"ls", "--home", fx.home, "--json"}, {"ls", "projects", "--home", fx.home}} {
		var stderr bytes.Buffer
		if code := cli.Run(context.Background(), args, failingWriter{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "write output failed") {
			t.Fatalf("write failure for %v: code=%d stderr=%q", args, code, stderr.String())
		}
	}
}

func TestRunLSUsesEnvHome(t *testing.T) {
	fx := seedLSFixture(t)
	t.Setenv(core.EnvHome, fx.home)
	if items := decodeJSON[[]lsProjectJSON](t, runCLIOK(t, "ls", "projects", "--json")); len(items) != 2 {
		t.Fatalf("got %d projects via ERI_HOME, want 2", len(items))
	}
}
