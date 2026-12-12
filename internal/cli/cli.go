// Package cli implements the command-line interface for cmd/eri
// (run, serve, ls, version, and future timer subcommands).
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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

	if err := fs.Parse(args); err != nil {
		return 2
	}

	homeExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "home" {
			homeExplicit = true
		}
	})
	if homeExplicit && strings.TrimSpace(*homeFlag) == "" {
		_, _ = fmt.Fprintln(stderr, "flag --home requires a non-empty directory path")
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
	var rt *core.Runtime
	defer func() {
		if err := shutdownServeRuntime(rt, schedLock, shutdownTimeout); err != nil {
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
	rt, err = core.New(core.WithHome(homeDir), core.WithSchedulerLock(schedLock), core.WithSchedulerReady(ready))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "init runtime failed: %v\n", err)
		return 1
	}

	srv, err := server.New(rt)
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
	if rt == nil {
		return lock.Release()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := rt.Shutdown(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		// The caller can leave, but the lock must outlive all background writes.
		// If the process exits first, the OS releases the lock.
		go func() {
			_ = rt.Shutdown(context.Background())
			_ = lock.Release()
		}()
		return err
	}
	return errors.Join(err, lock.Release())
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: eri <command> [flags]")
	_, _ = fmt.Fprintln(w, "Commands:")
	_, _ = fmt.Fprintln(w, "  run      Run a prompt in a new or existing session")
	_, _ = fmt.Fprintln(w, "  serve    Start the local Eri HTTP/SSE runtime server")
	_, _ = fmt.Fprintln(w, "  ls       List projects, sessions, and latest run status")
	_, _ = fmt.Fprintln(w, "  version  Print Eri version")
}
