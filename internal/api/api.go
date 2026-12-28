// Package api defines the command line of FBVault: its commands, flags, output
// and exit codes.
package api

import (
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/alecthomas/kong"
)

// The exit codes, as documented in the README.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// Run runs the command line args, without the program name, and returns the
// exit code. Command output goes to stdout, logs and errors to stderr.
func Run(args []string, version string, stdout, stderr io.Writer) int {
	var c cli
	helpShown := false
	parser, err := newParser(&c, stdout, stderr, func(int) { helpShown = true })
	if err != nil {
		return usageError(stderr, err)
	}

	ctx, err := parser.Parse(args)
	if helpShown {
		// Kong expects to exit after --help; as it didn't, it went on and may
		// have found a missing flag.
		return exitOK
	}
	if err != nil {
		return usageError(stderr, err)
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return usageError(stderr, err)
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	name := ctx.Selected().Name
	logger.Debug("run command", "command", name, "version", version)
	ctx.Bind(logger, buildVersion(version))
	ctx.BindTo(stdout, (*io.Writer)(nil))
	err = ctx.Run()
	if errors.Is(err, errUnknownCommand) {
		return usageError(stderr, err)
	}
	if err != nil {
		logger.Error("command failed", "command", name, "error", err)
		return exitFailed
	}
	return exitOK
}

// newParser returns the parser that fills c. It calls exit after --help.
func newParser(c *cli, stdout, stderr io.Writer, exit func(int)) (*kong.Kong, error) {
	parser, err := kong.New(c,
		kong.Name("fbvault"),
		kong.Description("Backs up and restores Firebird databases."),
		kong.Writers(stdout, stderr),
		kong.Exit(exit),
	)
	if err != nil {
		return nil, fmt.Errorf("define the command line: %w", err)
	}
	return parser, nil
}

func usageError(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "fbvault: %v\nRun \"fbvault help\" for the commands and flags.\n", err)
	return exitUsage
}
