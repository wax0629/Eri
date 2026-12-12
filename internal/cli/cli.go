// Package cli implements the command-line interface for cmd/eri
// (serve, ls, version, and future run / timer subcommands).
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
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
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

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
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
	defer func() { _ = schedLock.Release() }()

	rt, err := core.New(core.WithHome(homeDir), core.WithSchedulerLock(schedLock))
	if err != nil {
		_ = core.RemoveServerEndpoint(homeDir, 0)
		_, _ = fmt.Fprintf(stderr, "init runtime failed: %v\n", err)
		return 1
	}
	defer func() { _ = rt.Close() }()

	srv, err := server.New(rt)
	if err != nil {
		_ = core.RemoveServerEndpoint(rt.HomeDir(), 0)
		_, _ = fmt.Fprintf(stderr, "init server failed: %v\n", err)
		return 1
	}
	defer srv.Close()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addrFlag)
	if err != nil {
		_ = core.RemoveServerEndpoint(rt.HomeDir(), 0)
		_, _ = fmt.Fprintf(stderr, "listen %s failed: %v\n", *addrFlag, err)
		return 1
	}
	if err := rt.Start(ctx); err != nil {
		_ = ln.Close()
		_ = core.RemoveServerEndpoint(rt.HomeDir(), 0)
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
		_ = core.RemoveServerEndpoint(rt.HomeDir(), 0)
		_, _ = fmt.Fprintf(stderr, "write server endpoint failed: %v\n", err)
		return 1
	}
	defer func() { _ = core.RemoveServerEndpoint(rt.HomeDir(), os.Getpid()) }()

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
	}
	// Close active SSE streams immediately after Shutdown closes the listener so
	// listeners stop accepting new traffic first while in-flight short requests drain cleanly.
	httpServer.RegisterOnShutdown(srv.Close)

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.Serve(ln)
	}()

	_, _ = fmt.Fprintf(stdout, "eri listening on http://%s (home=%s)\n", ln.Addr().String(), rt.HomeDir())

	select {
	case <-ctx.Done():
		httpShutdownCtx, httpCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer httpCancel()
		httpErr := httpServer.Shutdown(httpShutdownCtx)
		if httpErr != nil {
			_ = httpServer.Close()
		}
		srv.Close()
		if serveErr := <-errCh; httpErr == nil && serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			httpErr = serveErr
		}
		rtShutdownCtx, rtCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer rtCancel()
		rtErr := rt.Shutdown(rtShutdownCtx)
		if httpErr != nil {
			_, _ = fmt.Fprintf(stderr, "shutdown error: %v\n", httpErr)
			return 1
		}
		if rtErr != nil {
			_, _ = fmt.Fprintf(stderr, "runtime shutdown error: %v\n", rtErr)
			return 1
		}
		return 0
	case err := <-errCh:
		srv.Close()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(stderr, "server error: %v\n", err)
			return 1
		}
		rtShutdownCtx, rtCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer rtCancel()
		if rtErr := rt.Shutdown(rtShutdownCtx); rtErr != nil {
			_, _ = fmt.Fprintf(stderr, "runtime shutdown error: %v\n", rtErr)
			return 1
		}
		return 0
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: eri <command> [flags]")
	_, _ = fmt.Fprintln(w, "Commands:")
	_, _ = fmt.Fprintln(w, "  serve    Start the local Eri HTTP/SSE runtime server")
	_, _ = fmt.Fprintln(w, "  ls       List projects, sessions, and latest run status")
	_, _ = fmt.Fprintln(w, "  version  Print Eri version")
}
