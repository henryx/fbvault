// Package api defines the command line of FBVault: its commands, flags, output
// and exit codes.
package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/alecthomas/kong"

	"fbvault/internal/config"
)

// The exit codes, as documented in the README.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// Run runs the command line args, without the program name, and returns the
// exit code. It finds environment variables with lookupEnv. Command output goes
// to stdout, logs and errors to stderr.
func Run(ctx context.Context, args []string, version string, lookupEnv func(string) (string, bool), stdout, stderr io.Writer) int {
	var c cli
	helpShown := false
	parser, err := newParser(&c, stdout, stderr, func(int) { helpShown = true })
	if err != nil {
		return usageError(stderr, err)
	}

	parsed, err := parser.Parse(args)
	if helpShown {
		// Kong expects to exit after --help; as it didn't, it went on and may
		// have found a missing flag.
		return exitOK
	}
	if err != nil {
		return usageError(stderr, err)
	}

	name := parsed.Selected().Name
	cfg, err := loadConfig(ctx, name, c.Config, globalFlags(parsed), lookupEnv)
	if err != nil {
		return usageError(stderr, err)
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	logger.Debug("run command", "command", name, "version", version, "settings", cfg)

	parsed.Bind(logger, cfg, buildVersion(version))
	parsed.BindTo(ctx, (*context.Context)(nil))
	parsed.BindTo(stdout, (*io.Writer)(nil))
	err = parsed.Run()
	if errors.Is(err, errUnknownCommand) || errors.Is(err, errTypeOfMode) || errors.Is(err, errSetWithoutDB) || errors.Is(err, errTimeout) || errors.Is(err, config.ErrMissing) {
		return usageError(stderr, err)
	}
	if err != nil {
		logger.Error("command failed", "command", name, "error", err)
		return exitFailed
	}
	return exitOK
}

// loadConfig returns the settings of a command. The commands version and help
// need none, so they work without a configuration, or with a wrong one: they
// get only the log level, from its flag.
func loadConfig(ctx context.Context, command, file string, flags map[string]string, lookupEnv func(string) (string, bool)) (*config.Config, error) {
	if command != "version" && command != "help" {
		if _, ok := flags["config"]; ok && file == "" {
			return nil, errors.New("--config: must not be empty")
		}
		return config.Load(ctx, config.Sources{File: file, Flags: flags, LookupEnv: lookupEnv})
	}
	if err := config.CheckFlags(flags); err != nil {
		return nil, err
	}
	cfg := &config.Config{}
	if level, ok := flags["log-level"]; ok {
		if err := cfg.LogLevel.UnmarshalText([]byte(level)); err != nil {
			return nil, fmt.Errorf("--log-level: %w", err)
		}
	}
	return cfg, nil
}

// globalFlags returns the values of the global flags on the command line, by
// name.
func globalFlags(parsed *kong.Context) map[string]string {
	flags := make(map[string]string)
	for _, path := range parsed.Path {
		if path.Flag != nil && slices.Contains(parsed.Model.Flags, path.Flag) {
			flags[path.Flag.Name] = fmt.Sprint(path.Flag.Target.Interface())
		}
	}
	return flags
}

// newParser returns the parser that fills c. It calls exit after --help.
func newParser(c *cli, stdout, stderr io.Writer, exit func(int)) (*kong.Kong, error) {
	vars := kong.Vars{"config_default": config.DefaultFile}
	for name, value := range config.Defaults() {
		vars[strings.ReplaceAll(name, "-", "_")+"_default"] = value
	}
	parser, err := kong.New(c,
		vars,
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
