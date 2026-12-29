// Fbvault backs up and restores Firebird databases.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"fbvault/internal/api"
)

// version is set by the Makefile.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal cancels the command, and a second one ends it at once.
	context.AfterFunc(ctx, stop)
	code := api.Run(ctx, os.Args[1:], version, os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
