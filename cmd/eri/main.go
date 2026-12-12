// Command eri is the single-binary entrypoint for the Eri CLI and local runtime server.
// It performs signal wiring only and contains no business logic.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/wax0629/eri/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
