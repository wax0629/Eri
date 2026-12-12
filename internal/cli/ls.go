package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	lsTargetSessions = "sessions"
	lsTargetProjects = "projects"

	lsUsageText = `Usage:
  eri ls [sessions] [--home <dir>] [--project <project_id>] [--all] [--json]
  eri ls projects [--home <dir>] [--json]
Flags:
  --home <dir>            override runtime home directory (default $ERI_HOME or ~/.eri)
  --project <project_id>  filter sessions by project ID (sessions only)
  --all                   include archived sessions (sessions only)
  --json                  output structured JSON
`
)

var errFlagHandled = errors.New("flag parse error")

type lsOptions struct {
	target          string
	home            string
	projectID       string
	includeArchived bool
	jsonOutput      bool
}

type projectSummary struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	RepoRef   string    `json:"repo_ref,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type runSummary struct {
	ID           string           `json:"id"`
	Status       store.RunStatus  `json:"status"`
	CurrentStep  int              `json:"current_step"`
	StopReason   model.StopReason `json:"stop_reason,omitempty"`
	ErrorMessage string           `json:"error_message,omitempty"`
	StartedAt    *time.Time       `json:"started_at,omitempty"`
	FinishedAt   *time.Time       `json:"finished_at,omitempty"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

type sessionSummary struct {
	ID              string      `json:"id"`
	ProjectID       string      `json:"project_id,omitempty"`
	ParentSessionID string      `json:"parent_session_id,omitempty"`
	Title           string      `json:"title,omitempty"`
	ActiveModel     string      `json:"active_model,omitempty"`
	State           string      `json:"state"`
	Paused          bool        `json:"paused"`
	ArchivedAt      *time.Time  `json:"archived_at,omitempty"`
	LastRun         *runSummary `json:"last_run,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

func runLS(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, helpRequested, err := parseLSArgs(args, stderr)
	if helpRequested {
		_, _ = io.WriteString(stdout, lsUsageText)
		return 0
	}
	if err != nil {
		if !errors.Is(err, errFlagHandled) {
			_, _ = fmt.Fprintln(stderr, err)
		}
		_, _ = io.WriteString(stderr, lsUsageText)
		return 2
	}

	st, ok, err := openLSStore(opts.home)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "open runtime store failed: %v\n", err)
		return 1
	}
	if !ok {
		if opts.target == lsTargetProjects {
			return emitLSOutput(stdout, stderr, opts.jsonOutput, []projectSummary{}, "No projects found.", "ID\tNAME\tREPO_REF\tCREATED_AT", nil)
		}
		return emitLSOutput(stdout, stderr, opts.jsonOutput, []sessionSummary{}, "No sessions found.", "ID\tTITLE\tPROJECT\tMODEL\tSTATE\tLAST_RUN\tUPDATED_AT", nil)
	}
	defer func() { _ = st.Close() }()

	if opts.target == lsTargetProjects {
		return runLSProjects(ctx, st, opts.jsonOutput, stdout, stderr)
	}
	return runLSSessions(ctx, st, opts, stdout, stderr)
}

func openLSStore(explicitHome string) (*store.Store, bool, error) {
	homeDir, err := core.ResolveHome(explicitHome)
	if err != nil {
		return nil, false, err
	}
	homeInfo, err := os.Stat(homeDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stat home directory %s: %w", homeDir, err)
	}
	if !homeInfo.IsDir() {
		return nil, false, fmt.Errorf("%w: %s is not a directory", core.ErrInvalidHome, homeDir)
	}
	dbPath := filepath.Join(homeDir, "state.db")
	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stat database %s: %w", dbPath, err)
	}
	if dbInfo.IsDir() {
		return nil, false, fmt.Errorf("database path %s is a directory", dbPath)
	}
	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return nil, false, err
	}
	return st, true, nil
}

func parseLSArgs(args []string, stderr io.Writer) (lsOptions, bool, error) {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	var opts lsOptions
	fs.StringVar(&opts.home, "home", "", "")
	fs.StringVar(&opts.projectID, "project", "", "")
	fs.BoolVar(&opts.includeArchived, "all", false, "")
	fs.BoolVar(&opts.jsonOutput, "json", false, "")

	positional, err := parseInterleavedFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return lsOptions{}, true, nil
		}
		return lsOptions{}, false, errFlagHandled
	}

	switch len(positional) {
	case 0:
		opts.target = lsTargetSessions
	case 1:
		if positional[0] != lsTargetSessions && positional[0] != lsTargetProjects {
			return lsOptions{}, false, fmt.Errorf("unknown ls target %q (expected sessions or projects)", positional[0])
		}
		opts.target = positional[0]
	default:
		return lsOptions{}, false, fmt.Errorf("expected at most one target (sessions or projects), got %d arguments", len(positional))
	}

	visited := make(map[string]bool, 4)
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	opts.home = strings.TrimSpace(opts.home)
	if visited["home"] && opts.home == "" {
		return lsOptions{}, false, errors.New("flag --home requires a non-empty directory path")
	}

	if opts.target == lsTargetProjects {
		for _, name := range []string{"project", "all"} {
			if visited[name] {
				return lsOptions{}, false, fmt.Errorf("flag --%s is only supported for sessions", name)
			}
		}
		return opts, false, nil
	}
	opts.projectID = strings.TrimSpace(opts.projectID)
	if visited["project"] && opts.projectID == "" {
		return lsOptions{}, false, errors.New("flag --project requires a non-empty project ID")
	}
	return opts, false, nil
}

// parseInterleavedFlags parses flags placed before or after positional targets
// while preserving standard flag.FlagSet syntax, values, and "--" handling.
func parseInterleavedFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	return parseInterleavedFlagsGuard(fs, args, "project")
}

func parseInterleavedFlagsGuard(fs *flag.FlagSet, args []string, noDashValueFlags ...string) ([]string, error) {
	type boolFlag interface{ IsBoolFlag() bool }

	guarded := make(map[string]struct{}, len(noDashValueFlags))
	for _, name := range noDashValueFlags {
		guarded[name] = struct{}{}
	}

	var positional []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(positional, args[1:]...), nil
		}
		if arg == "" || arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			args = args[1:]
			continue
		}

		consume := 1
		if !strings.Contains(arg, "=") {
			name := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
			if f := fs.Lookup(name); f != nil {
				if bf, ok := f.Value.(boolFlag); (!ok || !bf.IsBoolFlag()) && len(args) >= 2 {
					_, isGuarded := guarded[name]
					if !isGuarded || !strings.HasPrefix(args[1], "-") {
						consume = 2
					}
				}
			}
		}
		if err := fs.Parse(args[:consume]); err != nil {
			return nil, err
		}
		args = args[consume:]
	}
	return positional, nil
}

func runLSProjects(ctx context.Context, st *store.Store, jsonOutput bool, stdout, stderr io.Writer) int {
	projects, err := st.ListProjects(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "list projects failed: %v\n", err)
		return 1
	}
	items := make([]projectSummary, 0, len(projects))
	rows := make([]string, 0, len(projects))
	for _, p := range projects {
		items = append(items, projectSummary{ID: p.ID, Name: p.Name, RepoRef: p.RepoRef, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt})
		rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s",
			p.ID, displayCell(p.Name), displayCell(p.RepoRef), p.CreatedAt.UTC().Format(time.RFC3339)))
	}
	return emitLSOutput(stdout, stderr, jsonOutput, items, "No projects found.", "ID\tNAME\tREPO_REF\tCREATED_AT", rows)
}

func runLSSessions(ctx context.Context, st *store.Store, opts lsOptions, stdout, stderr io.Writer) int {
	sessions, err := st.ListSessions(ctx, store.ListSessionsFilter{ProjectID: opts.projectID, IncludeArchived: opts.includeArchived})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "list sessions failed: %v\n", err)
		return 1
	}

	items := make([]sessionSummary, 0, len(sessions))
	rows := make([]string, 0, len(sessions))
	for _, sess := range sessions {
		runs, err := st.ListRuns(ctx, sess.ID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "list runs for session %s failed: %v\n", sess.ID, err)
			return 1
		}
		item := sessionSummary{
			ID: sess.ID, ProjectID: sess.ProjectID, ParentSessionID: sess.ParentSessionID,
			Title: sess.Title, ActiveModel: sess.ActiveModel, State: sessionState(sess),
			Paused: sess.Paused, ArchivedAt: sess.ArchivedAt, CreatedAt: sess.CreatedAt, UpdatedAt: sess.UpdatedAt,
		}
		lastRun := "-"
		if len(runs) > 0 {
			last := selectLatestRun(runs)
			item.LastRun = &runSummary{
				ID: last.ID, Status: last.Status, CurrentStep: last.CurrentStep, StopReason: last.StopReason,
				ErrorMessage: last.ErrorMessage, StartedAt: last.StartedAt, FinishedAt: last.FinishedAt, UpdatedAt: last.UpdatedAt,
			}
			lastRun = fmt.Sprintf("%s(step=%d)", last.Status, last.CurrentStep)
		}
		items = append(items, item)
		rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s",
			item.ID, displayCell(item.Title), displayCell(item.ProjectID), displayCell(item.ActiveModel),
			item.State, lastRun, item.UpdatedAt.UTC().Format(time.RFC3339)))
	}
	return emitLSOutput(stdout, stderr, opts.jsonOutput, items, "No sessions found.", "ID\tTITLE\tPROJECT\tMODEL\tSTATE\tLAST_RUN\tUPDATED_AT", rows)
}

func emitLSOutput(stdout, stderr io.Writer, jsonOutput bool, items any, emptyMsg, header string, rows []string) int {
	var err error
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		err = enc.Encode(items)
	} else {
		err = writeTable(stdout, emptyMsg, header, rows)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", err)
		return 1
	}
	return 0
}

func writeTable(w io.Writer, emptyMsg, header string, rows []string) error {
	if len(rows) == 0 {
		_, err := fmt.Fprintln(w, emptyMsg)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, header); err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := fmt.Fprintln(tw, row); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func sessionState(sess store.Session) string {
	switch {
	case sess.ArchivedAt != nil:
		return "archived"
	case sess.Paused:
		return "paused"
	default:
		return "active"
	}
}

func selectLatestRun(runs []store.Run) store.Run {
	latest := runs[0]
	for _, r := range runs[1:] {
		if r.CreatedAt.After(latest.CreatedAt) || (r.CreatedAt.Equal(latest.CreatedAt) && r.ID > latest.ID) {
			latest = r
		}
	}
	return latest
}

func displayCell(s string) string {
	if cleaned := strings.Join(strings.Fields(s), " "); cleaned != "" {
		return cleaned
	}
	return "-"
}
