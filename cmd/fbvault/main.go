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
	code := api.Run(ctx, os.Args[1:], version, os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
