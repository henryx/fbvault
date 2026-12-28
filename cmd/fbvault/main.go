// Fbvault backs up and restores Firebird databases.
package main

import (
	"os"

	"fbvault/internal/api"
)

// version is set by the Makefile.
var version = "dev"

func main() {
	os.Exit(api.Run(os.Args[1:], version, os.Stdout, os.Stderr))
}
