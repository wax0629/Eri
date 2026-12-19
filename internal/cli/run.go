package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	runUsageText = `Usage:
  eri run [--home <dir>] [--session <id>] [--project <id>] [--model <ref>] [--max-steps <n>] [--max-budget <usd>] [--json] [<prompt>]
Flags:
  --home <dir>        override runtime home directory (default $ERI_HOME or ~/.eri)
  --session <id>      continue an existing session instead of creating a new one
  --project <id>      associate a newly created session with a project ID
  --model <ref>       initial active model for a new session (must match existing session if --session is set)
  --max-steps <n>     optional explicit maximum steps per Run (> 0; omit for unlimited; standalone mode only)
  --max-budget <usd>  optional explicit maximum USD budget per Run (> 0; omit for unlimited; standalone mode only; halts fail-closed when cost.status=unknown)
  --json              stream core events as NDJSON
`
	healthProbeTimeout    = 1 * time.Second
	abortWaitTimeout      = 5 * time.Second
	attributionPollPeriod = 250 * time.Millisecond
	maxConsecutiveResyncs = 16
)

type runOptions struct {
	home         string
	sessionID    string
	projectID    string
	modelRef     string
	maxSteps     int
	maxBudgetUSD float64
	jsonOutput   bool
	prompt       string
}

func runRun(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runRunWithCoreOptions(ctx, args, stdin, stdout, stderr)
}

func runRunWithCoreOptions(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, extraOpts ...core.Option) int {
	if ctx == nil {
		ctx = context.Background()
	}
	opts, helpRequested, err := parseRunArgs(ctx, args, stdin, stderr)
	if helpRequested {
		_, _ = io.WriteString(stdout, runUsageText)
		return 0
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_, _ = fmt.Fprintf(stderr, "canceled while reading prompt: %v\n", err)
			return 1
		}
		if !errors.Is(err, errFlagHandled) {
			_, _ = fmt.Fprintln(stderr, err)
		}
		_, _ = io.WriteString(stderr, runUsageText)
		return 2
	}

	homeDir, err := core.ResolveHome(opts.home)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve home directory failed: %v\n", err)
		return 1
	}
	absHome, err := filepath.Abs(homeDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve home directory failed: %v\n", err)
		return 1
	}

	if len(extraOpts) == 0 {
		baseURL, expectedInstanceID, active, probeErr := detectActiveServer(ctx, absHome)
		if probeErr != nil {
			_, _ = fmt.Fprintf(stderr, "probe active server failed: %v\n", probeErr)
			return 1
		}
		if active {
			return runViaServer(ctx, baseURL, expectedInstanceID, opts, stdout, stderr)
		}
	}
	return runStandalone(ctx, absHome, opts, stdout, stderr, extraOpts...)
}

func parseRunArgs(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) (runOptions, bool, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	var opts runOptions
	fs.StringVar(&opts.home, "home", "", "")
	fs.StringVar(&opts.sessionID, "session", "", "")
	fs.StringVar(&opts.projectID, "project", "", "")
	fs.StringVar(&opts.modelRef, "model", "", "")
	fs.IntVar(&opts.maxSteps, "max-steps", 0, "")
	fs.Float64Var(&opts.maxBudgetUSD, "max-budget", 0, "")
	fs.BoolVar(&opts.jsonOutput, "json", false, "")

	positional, err := parseInterleavedFlagsGuard(fs, args, "home", "session", "project", "model", "max-steps", "max-budget")
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return runOptions{}, true, nil
		}
		return runOptions{}, false, errFlagHandled
	}

	visited := make(map[string]bool, 7)
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	opts.home = strings.TrimSpace(opts.home)
	if visited["home"] && opts.home == "" {
		return runOptions{}, false, errors.New("flag --home requires a non-empty directory path")
	}
	opts.sessionID = strings.TrimSpace(opts.sessionID)
	if visited["session"] && !isValidIDArg(opts.sessionID) {
		return runOptions{}, false, errors.New("flag --session requires a valid non-empty session ID")
	}
	opts.projectID = strings.TrimSpace(opts.projectID)
	if visited["project"] && !isValidIDArg(opts.projectID) {
		return runOptions{}, false, errors.New("flag --project requires a valid non-empty project ID")
	}
	opts.modelRef = strings.TrimSpace(opts.modelRef)
	if visited["model"] {
		if opts.modelRef == "" {
			return runOptions{}, false, errors.New("flag --model requires a non-empty model reference")
		}
		if err := validateModelRefSyntax(opts.modelRef); err != nil {
			return runOptions{}, false, fmt.Errorf("flag --model: %w", err)
		}
	}
	if visited["max-steps"] && opts.maxSteps <= 0 {
		return runOptions{}, false, errors.New("flag --max-steps must be a positive integer")
	}
	if visited["max-budget"] && (math.IsNaN(opts.maxBudgetUSD) || math.IsInf(opts.maxBudgetUSD, 0) || opts.maxBudgetUSD <= 0) {
		return runOptions{}, false, errors.New("flag --max-budget must be a positive finite USD amount")
	}

	prompt, err := readRunPrompt(ctx, positional, stdin)
	if err != nil {
		return runOptions{}, false, err
	}
	if strings.TrimSpace(prompt) == "" {
		return runOptions{}, false, errors.New("prompt must not be empty")
	}
	opts.prompt = prompt
	return opts, false, nil
}

func isValidIDArg(id string) bool {
	return id != "" && strings.IndexFunc(id, unicode.IsSpace) < 0 && !hasControlRune(id)
}

type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

func readRunPrompt(ctx context.Context, positional []string, stdin io.Reader) (string, error) {
	if len(positional) == 0 || (len(positional) == 1 && positional[0] == "-") {
		if stdin == nil {
			return "", nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if d, ok := stdin.(readDeadliner); ok && d.SetReadDeadline(time.Time{}) == nil {
			stopCancel := context.AfterFunc(ctx, func() {
				_ = d.SetReadDeadline(time.Now())
			})
			defer func() {
				stopCancel()
				_ = d.SetReadDeadline(time.Time{})
			}()
		}
		raw, err := io.ReadAll(stdin)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("read prompt from stdin: %w", err)
		}
		return string(raw), nil
	}
	return strings.Join(positional, " "), nil
}

func validateModelRefSyntax(ref string) error {
	if strings.ContainsAny(ref, " \t\r\n") || hasControlRune(ref) {
		return errors.New("model reference must not contain whitespace or control characters")
	}
	if prov, mod, hasSlash := strings.Cut(ref, "/"); hasSlash && (prov == "" || mod == "") {
		return errors.New("model reference must be <provider>/<model> or <model>")
	}
	return nil
}

func hasControlRune(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func detectActiveServer(ctx context.Context, absHome string) (baseURL, expectedInstanceID string, active bool, err error) {
	ep, err := core.ReadServerEndpoint(absHome)
	if err != nil {
		return "", "", false, nil
	}
	baseURL = "http://" + normalizeConnectAddr(ep.Addr)
	probeCtx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		return "", "", false, nil
	}
	client := &http.Client{
		Timeout:   healthProbeTimeout,
		Transport: newDirectHTTPTransport(0),
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", "", false, ctx.Err()
		}
		return "", "", false, nil
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", "", false, nil
	}
	var health apiHealthResp
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		return "", "", false, nil
	}
	if health.Status != "ok" || !sameHomeDir(health.HomeDir, absHome) {
		return "", "", false, nil
	}
	return baseURL, cmp.Or(strings.TrimSpace(ep.InstanceID), parseHeaderCursor(resp.Header).InstanceID), true, nil
}

func normalizeConnectAddr(addr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return strings.TrimSpace(addr)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}

func sameHomeDir(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if infoA, errA := os.Stat(ca); errA == nil {
		if infoB, errB := os.Stat(cb); errB == nil {
			return os.SameFile(infoA, infoB)
		}
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func newCLIRunIdempotencyKey() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("cli_run_%x", time.Now().UTC().UnixNano())
	}
	return "cli_run_" + hex.EncodeToString(raw[:])
}

func validateExistingSessionPreconditions(sessID, projID, activeModel string, paused bool, archivedAt *time.Time, opts runOptions) error {
	if archivedAt != nil {
		return fmt.Errorf("session %s is archived", sessID)
	}
	if paused {
		return fmt.Errorf("session %s is paused; resume it before running", sessID)
	}
	if opts.projectID != "" && projID != opts.projectID {
		return fmt.Errorf("session %s belongs to project %q, not %q", sessID, projID, opts.projectID)
	}
	if opts.modelRef == "" {
		return nil
	}
	if strings.TrimSpace(opts.modelRef) == strings.TrimSpace(activeModel) {
		return nil
	}
	if activeModel == "" {
		return fmt.Errorf("session %s has no active_model set; --model %q does not match (use explicit model switch instead)", sessID, opts.modelRef)
	}
	return nil
}

func checkServerInstanceMatch(expected, actual string) error {
	if expected != "" && actual != "" && expected != actual {
		return fmt.Errorf("active server instance changed during request (expected %s, got %s)", expected, actual)
	}
	return nil
}

func runViaServer(ctx context.Context, baseURL, expectedInstanceID string, opts runOptions, stdout, stderr io.Writer) int {
	if opts.maxSteps > 0 || opts.maxBudgetUSD > 0 {
		_, _ = fmt.Fprintln(stderr, "flags --max-steps and --max-budget are only supported in standalone mode; configure them on eri serve instead")
		return 1
	}
	client := newCLIAPIClient(baseURL)

	var (
		sess       apiSession
		sessCursor core.EventCursor
		err        error
	)
	if opts.sessionID != "" {
		sess, sessCursor, err = client.getSession(ctx, opts.sessionID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "load session %s failed: %v\n", opts.sessionID, err)
			return 1
		}
		if err := checkServerInstanceMatch(expectedInstanceID, sessCursor.InstanceID); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		if err := validateExistingServerSession(ctx, client, sess, opts); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	} else {
		sess, sessCursor, err = client.createSession(ctx, opts.projectID, opts.modelRef)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "create session failed: %v\n", err)
			return 1
		}
		if err := checkServerInstanceMatch(expectedInstanceID, sessCursor.InstanceID); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}

	idemKey := newCLIRunIdempotencyKey()
	sendResp, postCursor, err := client.sendMessage(ctx, sess.ID, idemKey, opts.prompt)
	if err != nil {
		var apiErr *apiClientError
		if ctx.Err() != nil || !errors.As(err, &apiErr) {
			_, _ = fmt.Fprintf(stderr, "submit message failed (%v); submission status is unknown and task may still be queued (session_id=%s, idempotency_key=%s)\n", err, sess.ID, idemKey)
			return 1
		}
		_, _ = fmt.Fprintf(stderr, "submit message failed: %v\n", err)
		return 1
	}
	if err := checkServerInstanceMatch(expectedInstanceID, postCursor.InstanceID); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if sendResp.Status == store.InboxEventStatusDiscarded {
		_, _ = fmt.Fprintf(stderr, "message event %s was discarded before execution\n", sendResp.EventID)
		return 1
	}

	tracker := newRunOutputTracker(sess.ID, sendResp.EventID, sendResp.RunID, cmp.Or(postCursor.InstanceID, expectedInstanceID), opts.jsonOutput, stdout)
	return streamViaServer(ctx, client, tracker, postCursor, stderr)
}

func validateExistingServerSession(ctx context.Context, client *cliAPIClient, sess apiSession, opts runOptions) error {
	if err := validateExistingSessionPreconditions(sess.ID, sess.ProjectID, sess.ActiveModel, sess.Paused, sess.ArchivedAt, opts); err != nil {
		return err
	}
	if opts.modelRef == "" || strings.TrimSpace(opts.modelRef) == strings.TrimSpace(sess.ActiveModel) {
		return nil
	}
	grouped, _, err := client.getModels(ctx)
	if err != nil {
		return fmt.Errorf("resolve models for session %s failed: %w", sess.ID, err)
	}
	reqCanon, reqFound, reqAmbig := resolveGroupedModelRef(grouped, opts.modelRef)
	if reqAmbig {
		return fmt.Errorf("model %q is ambiguous across multiple providers", opts.modelRef)
	}
	sessCanon, sessFound, _ := resolveGroupedModelRef(grouped, sess.ActiveModel)
	if reqFound && sessFound && reqCanon == sessCanon {
		return nil
	}
	return fmt.Errorf("session %s already uses active_model %q; --model %q does not match (use explicit model switch instead)", sess.ID, sess.ActiveModel, opts.modelRef)
}

func resolveGroupedModelRef(grouped model.GroupedModels, ref string) (canonical string, found, ambiguous bool) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "", false, false
	}
	var all []model.CatalogEntry
	all = append(all, grouped.Favorites...)
	for i := range grouped.Providers {
		all = append(all, grouped.Providers[i].Models...)
	}
	if strings.Contains(trimmed, "/") {
		for _, e := range all {
			if e.Ref == trimmed {
				return e.Ref, true, false
			}
		}
		return "", false, false
	}
	var matches []string
	for _, e := range all {
		if e.Spec.Model == trimmed {
			matches = append(matches, e.Ref)
		}
	}
	switch len(matches) {
	case 0:
		return "", false, false
	case 1:
		return matches[0], true, false
	default:
		return "", false, true
	}
}

func streamViaServer(ctx context.Context, client *cliAPIClient, tracker *runOutputTracker, cursor core.EventCursor, stderr io.Writer) int {
	resyncCount := 0
	ignoredRunIDs := make(map[string]struct{})
	for {
		if ctx.Err() != nil {
			return handleServerCancel(client, tracker, nil, nil, stderr)
		}
		nextCursor, done, exitCode, shouldResync := consumeServerSSEAttempt(ctx, client, tracker, cursor, &resyncCount, ignoredRunIDs, stderr)
		if done {
			return exitCode
		}
		if shouldResync {
			cursor = nextCursor
		}
	}
}

func consumeServerSSEAttempt(
	ctx context.Context,
	client *cliAPIClient,
	tracker *runOutputTracker,
	cursor core.EventCursor,
	resyncCount *int,
	ignoredRunIDs map[string]struct{},
	stderr io.Writer,
) (nextCursor core.EventCursor, done bool, exitCode int, shouldResync bool) {
	sseCtx, sseCancel := context.WithCancel(context.Background())
	stopConnectCancel := context.AfterFunc(ctx, sseCancel)
	resp, err := client.openEvents(sseCtx, tracker.sessionID, cursor)
	if !stopConnectCancel() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		sseCancel()
		return cursor, true, handleServerCancel(client, tracker, nil, nil, stderr), false
	}
	if err != nil {
		sseCancel()
		if ctx.Err() != nil {
			return cursor, true, handleServerCancel(client, tracker, nil, nil, stderr), false
		}
		_, _ = fmt.Fprintf(stderr, "subscribe to server events failed: %v\n", err)
		return cursor, true, 1, false
	}
	defer func() {
		sseCancel()
		_ = resp.Body.Close()
	}()

	evCh := make(chan core.Event, 64)
	errCh := make(chan error, 1)
	go func() {
		defer close(evCh)
		errCh <- readSSEEvents(sseCtx, resp.Body, evCh)
	}()

	attrTicker := time.NewTicker(attributionPollPeriod)
	defer attrTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return cursor, true, handleServerCancel(client, tracker, sseCancel, evCh, stderr), false

		case <-attrTicker.C:
			if tracker.targetRunID != "" {
				continue
			}
			code, _, terminal, err := checkServerAttribution(ctx, client, tracker, stderr)
			if err != nil {
				if ctx.Err() != nil {
					return cursor, true, handleServerCancel(client, tracker, sseCancel, evCh, stderr), false
				}
				_, _ = fmt.Fprintf(stderr, "server disconnected while checking event %s: %v\n", tracker.eventID, err)
				return cursor, true, 1, false
			}
			if terminal {
				return cursor, true, code, false
			}

		case ev, ok := <-evCh:
			if !ok {
				streamErr := <-errCh
				if ctx.Err() != nil {
					return cursor, true, handleServerCancel(client, tracker, nil, nil, stderr), false
				}
				_, _ = fmt.Fprintf(stderr, "server disconnected before run finished: %v\n", cmp.Or(streamErr, io.EOF))
				return cursor, true, 1, false
			}
			if ev.Type == core.EventResyncRequired {
				sseCancel()
				_ = resp.Body.Close()
				for range evCh {
				}
				*resyncCount++
				if *resyncCount > maxConsecutiveResyncs {
					_, _ = fmt.Fprintf(stderr, "too many consecutive resync_required frames (%d)\n", *resyncCount)
					return cursor, true, 1, false
				}
				resyncedCursor, terminal, code, err := resyncViaServer(ctx, client, tracker, stderr)
				if err != nil {
					if ctx.Err() != nil {
						return cursor, true, handleServerCancel(client, tracker, nil, nil, stderr), false
					}
					_, _ = fmt.Fprintf(stderr, "resync from server failed: %v\n", err)
					return cursor, true, 1, false
				}
				if terminal {
					return resyncedCursor, true, code, false
				}
				return resyncedCursor, false, 0, true
			}

			*resyncCount = 0
			if ev.Seq > 0 {
				cursor = core.EventCursor{InstanceID: cmp.Or(ev.InstanceID, cursor.InstanceID), Seq: ev.Seq}
			}
			if ev.Type != core.EventInboxUpdated && tracker.targetRunID == "" && ev.RunID != "" && ev.SessionID == tracker.sessionID {
				if _, ignored := ignoredRunIDs[ev.RunID]; !ignored {
					inboxEv, _, err := client.getInboxEvent(ctx, tracker.eventID)
					if err != nil {
						if ctx.Err() != nil {
							return cursor, true, handleServerCancel(client, tracker, sseCancel, evCh, stderr), false
						}
						_, _ = fmt.Fprintf(stderr, "server disconnected while resolving inbox event %s: %v\n", tracker.eventID, err)
						return cursor, true, 1, false
					}
					if inboxEv.Status == store.InboxEventStatusDiscarded {
						return cursor, true, tracker.finish(store.RunStatusFailed, "inbox event was discarded before execution", stderr), false
					}
					if inboxEv.RunID == "" {
						ignoredRunIDs[ev.RunID] = struct{}{}
					} else {
						tracker.targetRunID = inboxEv.RunID
						if ev.RunID != tracker.targetRunID {
							ignoredRunIDs[ev.RunID] = struct{}{}
						}
						if ev.RunID != tracker.targetRunID || ev.Type != core.EventRunStarted {
							msgs, snapCursor, mErr := client.listSessionMessagesAfter(ctx, tracker.sessionID, tracker.reconciledUpToSeq)
							if mErr != nil {
								if ctx.Err() != nil {
									return cursor, true, handleServerCancel(client, tracker, sseCancel, evCh, stderr), false
								}
								_, _ = fmt.Fprintf(stderr, "recover session messages for run %s failed: %v\n", tracker.targetRunID, mErr)
								return cursor, true, 1, false
							}
							tracker.setInstanceID(snapCursor.InstanceID)
							if rErr := tracker.reconcileMessages(msgs); rErr != nil {
								_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", rErr)
								return cursor, true, 1, false
							}
							if ev.RunID == tracker.targetRunID && ev.Type == core.EventStreamEvent {
								tracker.deferStreamUpTo(ev.StepNo)
							}
						}
					}
				}
			}

			status, errMsg, finished, writeErr := tracker.handleEvent(ev)
			if writeErr != nil {
				_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", writeErr)
				return cursor, true, 1, false
			}
			if finished {
				return cursor, true, tracker.finish(status, errMsg, stderr), false
			}
		}
	}
}

func serverResyncDeps(client *cliAPIClient) resyncDeps {
	return resyncDeps{
		fetchMsgs: func(c context.Context, sessionID string, afterSeq int64) ([]reconciledMessage, core.EventCursor, error) {
			return client.listSessionMessagesAfter(c, sessionID, afterSeq)
		},
		fetchInbox: func(c context.Context, eventID string) (store.InboxEventStatus, string, error) {
			ev, _, err := client.getInboxEvent(c, eventID)
			return ev.Status, ev.RunID, err
		},
		fetchRun: func(c context.Context, runID string) (reconciledRun, error) {
			r, _, err := client.getRun(c, runID)
			return r, err
		},
	}
}

func checkServerAttribution(ctx context.Context, client *cliAPIClient, tracker *runOutputTracker, stderr io.Writer) (exitCode int, resolved, terminal bool, err error) {
	deps := serverResyncDeps(client)
	status, runID, err := deps.fetchInbox(ctx, tracker.eventID)
	if err != nil {
		return 1, false, false, err
	}
	if status == store.InboxEventStatusDiscarded {
		return tracker.finish(store.RunStatusFailed, "inbox event was discarded before execution", stderr), true, true, nil
	}
	if runID == "" {
		return 0, false, false, nil
	}
	tracker.targetRunID = runID
	runObj, err := deps.fetchRun(ctx, tracker.targetRunID)
	if err != nil {
		return 1, true, false, err
	}
	if runObj.Status.IsTerminal() {
		return finishRecoveredTerminalRun(ctx, tracker, deps, runObj, stderr), true, true, nil
	}
	msgs, snapCursor, err := deps.fetchMsgs(ctx, tracker.sessionID, tracker.reconciledUpToSeq)
	if err != nil {
		return 1, true, false, err
	}
	tracker.setInstanceID(snapCursor.InstanceID)
	if rErr := tracker.reconcileMessages(msgs); rErr != nil {
		_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", rErr)
		return 1, true, true, nil
	}
	tracker.deferStreamUpTo(max(runObj.CurrentStep+1, tracker.lastSeenStep))
	return 0, true, false, nil
}

func resyncViaServer(ctx context.Context, client *cliAPIClient, tracker *runOutputTracker, stderr io.Writer) (core.EventCursor, bool, int, error) {
	return resyncRunSnapshot(ctx, tracker, serverResyncDeps(client), stderr)
}

type resyncDeps struct {
	fetchMsgs  func(context.Context, string, int64) ([]reconciledMessage, core.EventCursor, error)
	fetchInbox func(context.Context, string) (store.InboxEventStatus, string, error)
	fetchRun   func(context.Context, string) (reconciledRun, error)
}

func resyncRunSnapshot(ctx context.Context, tracker *runOutputTracker, deps resyncDeps, stderr io.Writer) (nextCursor core.EventCursor, terminal bool, exitCode int, err error) {
	msgs, snapCursor, err := deps.fetchMsgs(ctx, tracker.sessionID, tracker.reconciledUpToSeq)
	if err != nil {
		return core.EventCursor{}, false, 1, err
	}
	tracker.setInstanceID(snapCursor.InstanceID)
	if tracker.targetRunID == "" {
		status, runID, err := deps.fetchInbox(ctx, tracker.eventID)
		if err != nil {
			return core.EventCursor{}, false, 1, err
		}
		if status == store.InboxEventStatusDiscarded {
			return snapCursor, true, tracker.finish(store.RunStatusFailed, "inbox event was discarded before execution", stderr), nil
		}
		if runID != "" {
			tracker.targetRunID = runID
		}
	}
	if tracker.targetRunID != "" {
		runObj, err := deps.fetchRun(ctx, tracker.targetRunID)
		if err != nil {
			return core.EventCursor{}, false, 1, err
		}
		if runObj.Status.IsTerminal() {
			finalMsgs, finalCursor, err := deps.fetchMsgs(ctx, tracker.sessionID, tracker.reconciledUpToSeq)
			if err != nil {
				return core.EventCursor{}, false, 1, err
			}
			tracker.setInstanceID(finalCursor.InstanceID)
			if err := tracker.reconcileMessages(finalMsgs); err != nil {
				_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", err)
				return snapCursor, true, 1, nil
			}
			if err := tracker.emitRecoveredRunFinished(runObj); err != nil {
				_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", err)
				return snapCursor, true, 1, nil
			}
			return snapCursor, true, tracker.finish(runObj.Status, runObj.ErrorMessage, stderr), nil
		}
		tracker.deferStreamUpTo(max(runObj.CurrentStep+1, tracker.lastSeenStep))
	}
	if err := tracker.reconcileMessages(msgs); err != nil {
		_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", err)
		return snapCursor, true, 1, nil
	}
	return snapCursor, false, 0, nil
}

func finishRecoveredTerminalRun(ctx context.Context, tracker *runOutputTracker, deps resyncDeps, runObj reconciledRun, stderr io.Writer) int {
	msgs, snapCursor, mErr := deps.fetchMsgs(ctx, tracker.sessionID, tracker.reconciledUpToSeq)
	if mErr != nil {
		_, _ = fmt.Fprintf(stderr, "recover session messages for run %s failed: %v\n", runObj.ID, mErr)
		return 1
	}
	tracker.setInstanceID(snapCursor.InstanceID)
	if rErr := tracker.reconcileMessages(msgs); rErr != nil {
		_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", rErr)
		return 1
	}
	if err := tracker.emitRecoveredRunFinished(runObj); err != nil {
		_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", err)
		return 1
	}
	return tracker.finish(runObj.Status, runObj.ErrorMessage, stderr)
}

func handleServerCancel(
	client *cliAPIClient,
	tracker *runOutputTracker,
	cancelStream func(),
	evCh <-chan core.Event,
	stderr io.Writer,
) int {
	deps := serverResyncDeps(client)
	return handleCancelWithActions(
		tracker,
		evCh,
		cancelStream,
		deps,
		func(c context.Context, runID string) (bool, error) {
			resp, _, err := client.abortRun(c, runID)
			return resp.Aborted, err
		},
		stderr,
	)
}

func handleCancelWithActions(
	tracker *runOutputTracker,
	evCh <-chan core.Event,
	cancelStream func(),
	deps resyncDeps,
	abortRunFn func(context.Context, string) (bool, error),
	stderr io.Writer,
) int {
	cancelCtx, cancel := context.WithTimeout(context.Background(), abortWaitTimeout)
	defer cancel()

	if tracker.targetRunID == "" && tracker.eventID != "" {
		if status, runID, err := deps.fetchInbox(cancelCtx, tracker.eventID); err == nil {
			if runID != "" {
				tracker.targetRunID = runID
			} else if status == store.InboxEventStatusDiscarded {
				if cancelStream != nil {
					cancelStream()
				}
				return tracker.finish(store.RunStatusFailed, "inbox event was discarded before execution", stderr)
			}
		}
	}

	if tracker.targetRunID == "" {
		if cancelStream != nil {
			cancelStream()
		}
		_, _ = fmt.Fprintf(stderr, "canceled before target run_id was assigned; task may still be queued (event_id=%s, session_id=%s)\n", tracker.eventID, tracker.sessionID)
		return 1
	}

	aborted, err := abortRunFn(cancelCtx, tracker.targetRunID)
	if err != nil {
		if cancelStream != nil {
			cancelStream()
		}
		_, _ = fmt.Fprintf(stderr, "abort run %s failed: %v\n", tracker.targetRunID, err)
		return 1
	}
	if !aborted {
		if runObj, rErr := deps.fetchRun(cancelCtx, tracker.targetRunID); rErr == nil && runObj.Status.IsTerminal() {
			if cancelStream != nil {
				cancelStream()
			}
			return finishRecoveredTerminalRun(cancelCtx, tracker, deps, runObj, stderr)
		}
	}

	if evCh != nil {
		if cancelStream != nil {
			defer cancelStream()
		}
		for {
			select {
			case <-cancelCtx.Done():
				return pollTerminalRun(cancelCtx, tracker, deps, stderr)
			case ev, ok := <-evCh:
				if !ok {
					return pollTerminalRun(cancelCtx, tracker, deps, stderr)
				}
				if ev.Type == core.EventResyncRequired {
					return pollTerminalRun(cancelCtx, tracker, deps, stderr)
				}
				status, errMsg, done, writeErr := tracker.handleEvent(ev)
				if writeErr != nil {
					_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", writeErr)
					return 1
				}
				if done {
					return tracker.finish(status, errMsg, stderr)
				}
			}
		}
	}
	return pollTerminalRun(cancelCtx, tracker, deps, stderr)
}

func pollTerminalRun(ctx context.Context, tracker *runOutputTracker, deps resyncDeps, stderr io.Writer) int {
	for {
		runObj, err := deps.fetchRun(ctx, tracker.targetRunID)
		if err == nil && runObj.Status.IsTerminal() {
			return finishRecoveredTerminalRun(ctx, tracker, deps, runObj, stderr)
		}
		if ctx.Err() != nil {
			_, _ = fmt.Fprintf(stderr, "run %s abort requested, timed out waiting for terminal status\n", tracker.targetRunID)
			return 1
		}
		select {
		case <-ctx.Done():
			_, _ = fmt.Fprintf(stderr, "run %s abort requested, timed out waiting for terminal status\n", tracker.targetRunID)
			return 1
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func runStandalone(ctx context.Context, absHome string, opts runOptions, stdout, stderr io.Writer, extraOpts ...core.Option) (code int) {
	schedLock, err := core.AcquireSchedulerLock(absHome)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "acquire scheduler lock failed: %v\n", err)
		return 1
	}

	targetSessionID := opts.sessionID
	if targetSessionID == "" {
		targetSessionID = store.NewSessionID()
	}

	var host *HostRuntime
	defer func() {
		if err := shutdownHostRuntime(host, schedLock, shutdownTimeout); err != nil {
			_, _ = fmt.Fprintf(stderr, "runtime shutdown error: %v\n", err)
			code = 1
		}
	}()

	var hostOpts HostOptions
	if opts.maxBudgetUSD > 0 {
		hostOpts.WatchdogConfig.MaxBudgetUSD = opts.maxBudgetUSD
	}
	rtOpts := []core.Option{
		core.WithSchedulerLock(schedLock),
		core.WithSchedulerSession(targetSessionID),
		core.WithWorkerCount(1),
	}
	if opts.maxSteps > 0 {
		rtOpts = append(rtOpts, core.WithMaxSteps(opts.maxSteps))
	}
	rtOpts = append(rtOpts, extraOpts...)
	host, err = NewHostRuntimeWithOptions(absHome, hostOpts, rtOpts...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "init runtime failed: %v\n", err)
		return 1
	}
	rt := host.Runtime

	if err := resolveStandaloneSession(ctx, rt, targetSessionID, opts); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	if err := rt.Start(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "start runtime failed: %v\n", err)
		return 1
	}

	sub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{
		SessionID:  targetSessionID,
		BufferSize: 256,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "subscribe runtime events failed: %v\n", err)
		return 1
	}

	ev, _, err := rt.SendUserMessage(ctx, core.SendUserMessageRequest{
		IdempotencyKey: newCLIRunIdempotencyKey(),
		SessionID:      targetSessionID,
		Text:           opts.prompt,
	})
	if err != nil {
		_ = sub.Close()
		_, _ = fmt.Fprintf(stderr, "submit message failed: %v\n", err)
		return 1
	}

	tracker := newRunOutputTracker(targetSessionID, ev.ID, ev.RunID, rt.Events().InstanceID(), opts.jsonOutput, stdout)
	return streamStandalone(ctx, rt, sub, tracker, stderr)
}

func resolveStandaloneSession(ctx context.Context, rt *core.Runtime, targetSessionID string, opts runOptions) error {
	if opts.sessionID != "" {
		sess, err := rt.Store().GetSession(ctx, opts.sessionID)
		if err != nil {
			return fmt.Errorf("load session %s failed: %w", opts.sessionID, err)
		}
		if err := validateStandaloneSession(rt, sess, opts); err != nil {
			return err
		}
		return nil
	}

	if opts.projectID != "" {
		if _, err := rt.Store().GetProject(ctx, opts.projectID); err != nil {
			return fmt.Errorf("load project %s failed: %w", opts.projectID, err)
		}
	}

	activeModel, err := resolveStandaloneCreateModel(rt, opts.modelRef)
	if err != nil {
		return err
	}
	if _, err := rt.Store().CreateSession(ctx, store.Session{
		ID:          targetSessionID,
		ProjectID:   opts.projectID,
		ActiveModel: activeModel,
	}); err != nil {
		return fmt.Errorf("create session failed: %w", err)
	}
	return nil
}

func validateStandaloneSession(rt *core.Runtime, sess store.Session, opts runOptions) error {
	if err := validateExistingSessionPreconditions(sess.ID, sess.ProjectID, sess.ActiveModel, sess.Paused, sess.ArchivedAt, opts); err != nil {
		return err
	}
	if opts.modelRef == "" || strings.TrimSpace(opts.modelRef) == strings.TrimSpace(sess.ActiveModel) {
		return nil
	}
	reqSpec, reqErr := rt.Models().Resolve(opts.modelRef)
	if errors.Is(reqErr, model.ErrAmbiguousModel) {
		return fmt.Errorf("model %q is ambiguous across multiple providers", opts.modelRef)
	}
	sessSpec, sessErr := rt.Models().Resolve(sess.ActiveModel)
	if reqErr == nil && sessErr == nil &&
		model.FormatModelRef(reqSpec.Provider, reqSpec.Model) == model.FormatModelRef(sessSpec.Provider, sessSpec.Model) {
		return nil
	}
	return fmt.Errorf("session %s already uses active_model %q; --model %q does not match (use explicit model switch instead)", sess.ID, sess.ActiveModel, opts.modelRef)
}

func resolveStandaloneCreateModel(rt *core.Runtime, requested string) (string, error) {
	if requested != "" {
		spec, err := rt.Models().Resolve(requested)
		if err == nil {
			return model.FormatModelRef(spec.Provider, spec.Model), nil
		}
		if !errors.Is(err, model.ErrModelNotFound) {
			return "", fmt.Errorf("resolve model %q failed: %w", requested, err)
		}
		provSpec, _, pErr := rt.ResolveProvider(requested)
		if pErr != nil {
			return "", fmt.Errorf("resolve model %q failed: %w", requested, err)
		}
		return model.FormatModelRef(provSpec.Provider, provSpec.Model), nil
	}
	def := strings.TrimSpace(rt.DefaultModel())
	if def == "" {
		return "", nil
	}
	if spec, err := rt.Models().Resolve(def); err == nil {
		return model.FormatModelRef(spec.Provider, spec.Model), nil
	}
	return def, nil
}

func standaloneResyncDeps(rt *core.Runtime) resyncDeps {
	return resyncDeps{
		fetchMsgs: func(c context.Context, sessionID string, _ int64) ([]reconciledMessage, core.EventCursor, error) {
			snapCursor := rt.Events().SnapshotCursor()
			msgs, err := rt.Store().ListMessages(c, sessionID)
			if err != nil {
				return nil, core.EventCursor{}, err
			}
			return storedMessagesToReconciled(msgs), snapCursor, nil
		},
		fetchInbox: func(c context.Context, eventID string) (store.InboxEventStatus, string, error) {
			ev, err := rt.Store().GetEventByID(c, eventID)
			return ev.Status, ev.RunID, err
		},
		fetchRun: func(c context.Context, runID string) (reconciledRun, error) {
			r, err := rt.Store().GetRun(c, runID)
			return storeRunToReconciled(r), err
		},
	}
}

func streamStandalone(ctx context.Context, rt *core.Runtime, sub *core.Subscription, tracker *runOutputTracker, stderr io.Writer) int {
	defer func() {
		if sub != nil {
			_ = sub.Close()
		}
	}()

	deps := standaloneResyncDeps(rt)
	events := sub.Events()
	resyncCount := 0
	for {
		select {
		case <-ctx.Done():
			return handleStandaloneCancel(rt, events, tracker, deps, stderr)
		case ev, ok := <-events:
			if !ok {
				return handleStandaloneCancel(rt, nil, tracker, deps, stderr)
			}
			if ev.Type == core.EventResyncRequired {
				resyncCount++
				if resyncCount > maxConsecutiveResyncs {
					_, _ = fmt.Fprintf(stderr, "too many consecutive resync_required events (%d)\n", resyncCount)
					return 1
				}
				_ = sub.Close()
				sub = nil
				snapCursor, terminal, code, err := resyncRunSnapshot(ctx, tracker, deps, stderr)
				if err != nil {
					if ctx.Err() != nil {
						return handleStandaloneCancel(rt, nil, tracker, deps, stderr)
					}
					_, _ = fmt.Fprintf(stderr, "resync runtime state failed: %v\n", err)
					return 1
				}
				if terminal {
					return code
				}
				afterSeq := snapCursor.Seq
				nextSub, err := rt.Events().Subscribe(context.Background(), core.SubscribeOptions{
					AfterSeq:             &afterSeq,
					InstanceID:           snapCursor.InstanceID,
					RequireInstanceMatch: true,
					SessionID:            tracker.sessionID,
					BufferSize:           256,
				})
				if err != nil {
					_, _ = fmt.Fprintf(stderr, "resubscribe runtime events failed: %v\n", err)
					return 1
				}
				sub = nextSub
				events = sub.Events()
				continue
			}

			resyncCount = 0
			status, errMsg, done, writeErr := tracker.handleEvent(ev)
			if writeErr != nil {
				_, _ = fmt.Fprintf(stderr, "write output failed: %v\n", writeErr)
				return 1
			}
			if done {
				return tracker.finish(status, errMsg, stderr)
			}
		}
	}
}

func handleStandaloneCancel(rt *core.Runtime, events <-chan core.Event, tracker *runOutputTracker, deps resyncDeps, stderr io.Writer) int {
	return handleCancelWithActions(
		tracker,
		events,
		nil,
		deps,
		func(c context.Context, runID string) (bool, error) {
			return rt.AbortRun(c, runID)
		},
		stderr,
	)
}
