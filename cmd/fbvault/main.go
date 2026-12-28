// Fbvault backs up and restores Firebird databases.
package main

import (
	"fmt"
	"os"
)

// version is set by the Makefile.
var version = "dev"

func main() {
	fmt.Fprintf(os.Stderr, "fbvault %s: no command is implemented yet\n", version)
	os.Exit(1)
}
