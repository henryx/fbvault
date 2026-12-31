// Package api defines the command line of FBVault: its commands, flags, output
// and exit codes.
package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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
	cfg, level, err := loadConfig(ctx, &c, parsed, lookupEnv)
	if err != nil {
		return usageError(stderr, err)
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	logger.Debug("run command", "command", name, "version", version, "settings", cfg)

	if cfg, ok := cfg.(*config.Config); ok && cfg.S3 != nil {
		warnUnsafe(logger, cfg.S3)
	}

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

// warnUnsafe warns if others on the network can read the backups, or pretend to
// be the S3 server.
func warnUnsafe(logger *slog.Logger, cfg *config.S3) {
	switch {
	case strings.HasPrefix(cfg.Endpoint, "http://"):
		logger.Warn("the connection to the S3 server is not encrypted: others on the network can read the backups", "repo-s3-endpoint", cfg.Endpoint)
	case !cfg.VerifyTLS:
		logger.Warn("the certificate of the S3 server is not checked: others on the network can pretend to be that server", "repo-s3-verify-tls", false)
	}
}

// loadConfig returns the settings of a command: a *config.AgentConfig for agent
// and a *config.Config for the others, and how much to log. The commands
// version and help need none, so they work without a configuration, or with a
// wrong one: they get only the log level, from its flag.
func loadConfig(ctx context.Context, c *cli, parsed *kong.Context, lookupEnv func(string) (string, bool)) (slog.LogValuer, slog.Level, error) {
	command, flags := parsed.Selected().Name, globalFlags(parsed)
	if command != "version" && command != "help" {
		if _, ok := flags["config"]; ok && c.Config == "" {
			return nil, 0, errors.New("--config: must not be empty")
		}
		src := config.Sources{File: c.Config, Flags: flags, LookupEnv: lookupEnv}
		if command == "agent" {
			maps.Copy(flags, givenFlags(parsed, parsed.Selected().Flags))
			cfg, err := config.LoadAgent(ctx, src)
			if err != nil {
				return nil, 0, err
			}
			return cfg, cfg.LogLevel, nil
		}
		cfg, err := config.Load(ctx, src, usesOf(command, c))
		if err != nil {
			return nil, 0, err
		}
		return cfg, cfg.LogLevel, nil
	}
	if err := config.CheckFlags(flags); err != nil {
		return nil, 0, err
	}
	cfg := &config.Config{}
	if level, ok := flags["log-level"]; ok {
		if err := cfg.LogLevel.UnmarshalText([]byte(level)); err != nil {
			return nil, 0, fmt.Errorf("--log-level: %w", err)
		}
	}
	return cfg, cfg.LogLevel, nil
}

// usesOf returns what a command uses, which tells the settings it needs.
func usesOf(command string, c *cli) config.Uses {
	switch command {
	case "list", "verify", "status", "cancel", "delete", "expire":
		return config.UsesRepository
	case "info":
		return config.UsesServer
	case "restore":
		if c.Restore.ListFiles {
			return config.UsesRepository
		}
	}
	return config.UsesFiles
}

// globalFlags returns the values of the global flags on the command line, by
// name.
func globalFlags(parsed *kong.Context) map[string]string {
	return givenFlags(parsed, parsed.Model.Flags)
}

// givenFlags returns the values of those of some flags that are on the command
// line, by name.
func givenFlags(parsed *kong.Context, of []*kong.Flag) map[string]string {
	flags := make(map[string]string)
	for _, path := range parsed.Path {
		if path.Flag != nil && slices.Contains(of, path.Flag) {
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
