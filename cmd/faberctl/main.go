// Command faberctl is the operator terminal CLI for the faber GitOps operator HTTP API.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/faberops/faber/internal/cli"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runMain(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func runMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if err := cli.Run(ctx, args, cli.Options{
		Version: version,
		Stdout:  stdout,
		Stderr:  stderr,
	}); err != nil {
		if _, werr := fmt.Fprintf(stderr, "faberctl: %v\n", err); werr != nil {
			return 1
		}
		return 1
	}
	return 0
}
