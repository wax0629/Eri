// Package cli implements the command-line interface for cmd/eri
// (run, serve, ls, version, and future timer subcommands).
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wax0629/eri/internal/server"
	"github.com/wax0629/eri/pkg/core"
)

const (
	// Version is the development version string reported by `eri version`.
	Version = "0.0.0-dev"

	defaultListenAddr = "127.0.0.1:8080"
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 5 * time.Second
)

// Run executes the Eri CLI and returns a process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return RunWithInput(ctx, args, os.Stdin, stdout, stderr)
}

// RunWithInput executes the Eri CLI with an explicit stdin reader and returns a process exit code.
func RunWithInput(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "run":
		return runRun(ctx, args[1:], stdin, stdout, stderr)
	case "version":
		_, _ = fmt.Fprintf(stdout, "eri %s\n", Version)
		return 0
	case "serve":
		return runServe(ctx, args[1:], stdout, stderr)
	case "ls":
		return runLS(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) (code int) {
	if ctx == nil {
		ctx = context.Background()
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", "", "override runtime home directory (default $ERI_HOME or ~/.eri)")
	addrFlag := fs.String("addr", defaultListenAddr, "HTTP listen address")
	maxStepsFlag := fs.Int("max-steps", 0, "optional explicit maximum steps per Run (> 0; omit for unlimited)")
	maxBudgetFlag := fs.Float64("max-budget", 0, "optional explicit maximum USD budget per Run (> 0; omit for unlimited; halts fail-closed when cost.status=unknown)")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	visited := make(map[string]bool, 4)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})
	if visited["home"] && strings.TrimSpace(*homeFlag) == "" {
		_, _ = fmt.Fprintln(stderr, "flag --home requires a non-empty directory path")
		return 2
	}
	if visited["max-steps"] && *maxStepsFlag <= 0 {
		_, _ = fmt.Fprintln(stderr, "flag --max-steps must be a positive integer")
		return 2
	}
	if visited["max-budget"] && (math.IsNaN(*maxBudgetFlag) || math.IsInf(*maxBudgetFlag, 0) || *maxBudgetFlag <= 0) {
		_, _ = fmt.Fprintln(stderr, "flag --max-budget must be a positive finite USD amount")
		return 2
	}

	homeDir, err := core.ResolveHome(*homeFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "resolve home directory failed: %v\n", err)
		return 1
	}
	schedLock, err := core.AcquireSchedulerLock(homeDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "acquire scheduler lock failed: %v\n", err)
		return 1
	}
	var host *HostRuntime
	defer func() {
		if err := shutdownHostRuntime(host, schedLock, shutdownTimeout); err != nil {
			_, _ = fmt.Fprintf(stderr, "runtime shutdown error: %v\n", err)
			code = 1
		}
	}()

	// Only the lock owner can retire a stale endpoint. Leave directories alone:
	// publication must fail if an unexpected directory occupies server.json.
	if info, err := os.Lstat(filepath.Join(homeDir, core.ServerEndpointFileName)); err == nil && !info.IsDir() {
		if err := core.RemoveServerEndpoint(homeDir, 0); err != nil {
			_, _ = fmt.Fprintf(stderr, "remove stale server endpoint failed: %v\n", err)
			return 1
		}
	}
	ready := make(chan struct{})
	var hostOpts HostOptions
	if *maxBudgetFlag > 0 {
		hostOpts.WatchdogConfig.MaxBudgetUSD = *maxBudgetFlag
	}
	rtOpts := []core.Option{core.WithSchedulerLock(schedLock), core.WithSchedulerReady(ready)}
	if *maxStepsFlag > 0 {
		rtOpts = append(rtOpts, core.WithMaxSteps(*maxStepsFlag))
	}
	host, err = NewHostRuntimeWithOptions(homeDir, hostOpts, rtOpts...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "init runtime failed: %v\n", err)
		return 1
	}
	rt := host.Runtime

	srv, err := server.New(
		rt,
		server.WithWorkspace(host.Workspace),
		server.WithProcesses(host.Processes),
		server.WithGit(host.Git),
		server.WithContext(host.Context),
		server.WithTelemetry(host.Telemetry),
		server.WithKnowledge(host.Knowledge),
	)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "init server failed: %v\n", err)
		return 1
	}
	defer srv.Close()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addrFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "listen %s failed: %v\n", *addrFlag, err)
		return 1
	}
	if err := rt.Start(ctx); err != nil {
		_ = ln.Close()
		_, _ = fmt.Fprintf(stderr, "start runtime failed: %v\n", err)
		return 1
	}
	if err := core.WriteServerEndpoint(rt.HomeDir(), core.ServerEndpoint{
		PID:        os.Getpid(),
		Addr:       ln.Addr().String(),
		InstanceID: rt.Events().InstanceID(),
		StartedAt:  time.Now().UTC(),
	}); err != nil {
		_ = ln.Close()
		_, _ = fmt.Fprintf(stderr, "write server endpoint failed: %v\n", err)
		return 1
	}
	close(ready)

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
	}
	// Close active SSE streams immediately after Shutdown closes the listener so
	// listeners stop accepting new traffic first while in-flight short requests drain cleanly.
	httpServer.RegisterOnShutdown(srv.Close)

	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		defer close(serveDone)
		serveErr = httpServer.Serve(ln)
	}()

	_, _ = fmt.Fprintf(stdout, "eri listening on http://%s (home=%s)\n", ln.Addr().String(), rt.HomeDir())

	select {
	case <-ctx.Done():
	case <-serveDone:
	}
	endpointErr := core.RemoveServerEndpoint(rt.HomeDir(), os.Getpid())
	httpCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	httpErr := httpServer.Shutdown(httpCtx)
	if httpErr != nil {
		_ = httpServer.Close()
	}
	<-serveDone
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	if err := errors.Join(serveErr, endpointErr, httpErr); err != nil {
		_, _ = fmt.Fprintf(stderr, "server shutdown error: %v\n", err)
		return 1
	}
	return 0
}

func shutdownServeRuntime(rt *core.Runtime, lock *core.SchedulerLock, timeout time.Duration) error {
	return shutdownRuntimeAndStore(rt, nil, lock, timeout)
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: eri <command> [flags]")
	_, _ = fmt.Fprintln(w, "Commands:")
	_, _ = fmt.Fprintln(w, "  run      Run a prompt in a new or existing session")
	_, _ = fmt.Fprintln(w, "  serve    Start the local Eri HTTP/SSE runtime server")
	_, _ = fmt.Fprintln(w, "  ls       List projects, sessions, and latest run status")
	_, _ = fmt.Fprintln(w, "  version  Print Eri version")
}
