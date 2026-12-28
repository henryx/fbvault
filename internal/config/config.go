// Package config reads the settings of FBVault from command-line flags,
// environment variables and the TOML configuration file.
package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// DefaultFile is the configuration file read when no other is named.
const DefaultFile = "/etc/fbvault/fbvault.toml"

const defaultPort = 3050

// Config holds the settings of the chosen stanza.
type Config struct {
	LogLevel       slog.Level
	Stanza         string
	SQLDSN         DSN
	SQLPassword    Secret
	SpoolPath      string // as the Firebird server sees it
	SpoolLocalPath string // as FBVault sees it
	Mode           string // how to make backups: physical, logical or archive
	DataPath       string // the folder of the databases, as the server sees it; empty: the paths are the same
	DataLocalPath  string // the same folder, as FBVault sees it
	CompressType   string
	LockPath       string // empty: in the repository
	RepoType       string
	RepoPath       string
	RetentionFull  int  // how many full backups of a database to keep; 0: all
	ExpireAuto     bool // expire the old backups after each backup
}

// LogValue returns the settings to log, without the password.
func (c *Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("stanza", c.Stanza),
		slog.String("sql-dsn", c.SQLDSN.String()),
		slog.String("spool-path", c.SpoolPath),
		slog.String("spool-local-path", c.SpoolLocalPath),
		slog.String("mode", c.Mode),
		slog.String("data-path", c.DataPath),
		slog.String("data-local-path", c.DataLocalPath),
		slog.String("compress-type", c.CompressType),
		slog.String("lock-path", c.LockPath),
		slog.String("repo-type", c.RepoType),
		slog.String("repo-path", c.RepoPath),
		slog.Int("repo-retention-full", c.RetentionFull),
		slog.Bool("repo-expire-auto", c.ExpireAuto),
	)
}

// Secret is a value that is not printed or logged; convert it to a string to
// use it.
type Secret string

const redacted = "REDACTED"

// String hides the value.
func (Secret) String() string { return redacted }

// GoString hides the value from the format %#v.
func (Secret) GoString() string { return redacted }

// MarshalText hides the value from JSON and the handlers of log/slog.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// DSN names a Firebird server and its user.
type DSN struct {
	User string
	Host string
	Port int
}

// String returns the DSN as user@host:port.
func (d DSN) String() string {
	return d.User + "@" + d.Address()
}

// Address returns the server as host:port.
func (d DSN) Address() string {
	return net.JoinHostPort(d.Host, strconv.Itoa(d.Port))
}

// errDSN doesn't have the value, which may hold a password by mistake.
var errDSN = errors.New("must be user@host[:port], without the password, which is the setting sql-password")

func parseDSN(s string) (DSN, error) {
	user, address, ok := strings.Cut(s, "@")
	if !ok || user == "" || strings.ContainsAny(user, ":/ ") || strings.ContainsAny(address, "@/ ") {
		return DSN{}, errDSN
	}
	host, port := address, strconv.Itoa(defaultPort)
	if inner, ok := strings.CutPrefix(address, "["); ok && strings.HasSuffix(inner, "]") {
		host = strings.TrimSuffix(inner, "]") // an IPv6 address without a port
	} else if strings.Contains(address, ":") {
		var err error
		if host, port, err = net.SplitHostPort(address); err != nil {
			return DSN{}, errDSN
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || host == "" {
		return DSN{}, errDSN
	}
	return DSN{User: user, Host: host, Port: int(n)}, nil
}

// stanzaName keeps the name of a stanza usable as the name of a folder.
var stanzaName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// setting describes a setting; its name is also that of its flag.
type setting struct {
	name     string
	fallback string // the default
	required bool
	number   bool               // a number in the file, rather than a string
	boolean  bool               // true or false in the file, without quotes
	check    func(string) error // nil: any value but an empty one
}

const (
	logLevel       = "log-level"
	stanza         = "stanza"
	sqlDSN         = "sql-dsn"
	sqlPassword    = "sql-password" //nolint:gosec // the name of the setting
	spoolPath      = "spool-path"
	spoolLocalPath = "spool-local-path"
	mode           = "mode"
	dataPath       = "data-path"
	dataLocalPath  = "data-local-path"
	compressType   = "compress-type"
	lockPath       = "lock-path"
	repoType       = "repo-type"
	repoPath       = "repo-path"
	retentionFull  = "repo-retention-full"
	expireAuto     = "repo-expire-auto"
)

// settings returns the settings, in the order of the README.
func settings() []setting {
	return []setting{
		{name: logLevel, fallback: "info", check: oneOf("debug", "info", "warn", "error")},
		{name: stanza, required: true, check: checkStanza},
		{name: sqlDSN, required: true, check: func(s string) error { _, err := parseDSN(s); return err }},
		{name: sqlPassword, check: func(string) error { return nil }},
		{name: spoolPath, required: true},
		{name: spoolLocalPath},
		{name: mode, fallback: "physical", check: oneOf("physical", "logical", "archive")},
		{name: dataPath},
		{name: dataLocalPath},
		{name: compressType, fallback: "none", check: oneOf("zst", "gz", "none")},
		{name: lockPath},
		{name: repoType, fallback: "local", check: oneOf("local")},
		{name: repoPath, fallback: "/var/lib/fbvault"},
		{name: retentionFull, number: true, check: func(s string) error { _, err := parseCount(s); return err }},
		{name: expireAuto, fallback: "false", boolean: true, check: oneOf("true", "false")},
	}
}

func oneOf(values ...string) func(string) error {
	return func(s string) error {
		if !slices.Contains(values, s) {
			return fmt.Errorf("must be one of %s, not %q", strings.Join(values, ", "), s)
		}
		return nil
	}
}

func parseCount(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("must be a number, 1 or more, not %q", s)
	}
	return n, nil
}

func checkStanza(s string) error {
	if !stanzaName.MatchString(s) {
		return fmt.Errorf("%q is not a stanza name: use letters, digits, '.', '_' and '-', starting with a letter or digit", s)
	}
	return nil
}

func (s setting) validate(value string) error {
	if s.check != nil {
		return s.check(value)
	}
	if value == "" {
		return errors.New("must not be empty")
	}
	return nil
}

func (s setting) variable() string {
	return "FBVAULT_" + strings.ToUpper(strings.ReplaceAll(s.name, "-", "_"))
}

// Defaults returns the default of each setting that has a fixed one.
func Defaults() map[string]string {
	defaults := make(map[string]string)
	for _, s := range settings() {
		if s.fallback != "" {
			defaults[s.name] = s.fallback
		}
	}
	return defaults
}

// Sources are the places the settings come from.
type Sources struct {
	// File is the configuration file. If it is empty, DefaultFile is read, if
	// it exists.
	File string
	// Flags are the values of the flags on the command line, by setting.
	Flags map[string]string
	// LookupEnv finds an environment variable, as os.LookupEnv does.
	LookupEnv func(string) (string, bool)
}

// CheckFlags checks the values of flags, by setting.
func CheckFlags(flags map[string]string) error {
	for _, s := range settings() {
		if value, ok := flags[s.name]; ok {
			if err := s.validate(value); err != nil {
				return fmt.Errorf("--%s: %w", s.name, err)
			}
		}
	}
	return nil
}

// ErrMissing means that a command needs a setting that no source has.
var ErrMissing = errors.New("missing required setting")

// Load reads the settings. The first source that has a setting wins: flags,
// environment variables, configuration file, default.
func Load(ctx context.Context, src Sources) (*Config, error) {
	if err := CheckFlags(src.Flags); err != nil {
		return nil, err
	}
	// Flags replace variables below; a wrong variable is an error even so.
	values := make(map[string]string)
	for _, s := range settings() {
		// An empty variable is the same as none.
		if value, ok := src.LookupEnv(s.variable()); ok && value != "" {
			if err := s.validate(value); err != nil {
				return nil, fmt.Errorf("%s: %w", s.variable(), err)
			}
			values[s.name] = value
		}
		if value, ok := src.Flags[s.name]; ok {
			values[s.name] = value
		}
	}

	fromFile, err := readFile(ctx, src.File, values[stanza])
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, s := range settings() {
		if _, ok := values[s.name]; ok {
			continue
		}
		if value, ok := fromFile[s.name]; ok {
			values[s.name] = value
		} else if s.required {
			missing = append(missing, s.name)
		} else {
			values[s.name] = s.fallback
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrMissing, strings.Join(missing, ", "))
	}
	return build(values)
}

// build makes a Config of checked values.
func build(values map[string]string) (*Config, error) {
	c := &Config{
		Stanza:         values[stanza],
		SQLPassword:    Secret(values[sqlPassword]),
		SpoolPath:      values[spoolPath],
		SpoolLocalPath: values[spoolLocalPath],
		Mode:           values[mode],
		DataPath:       values[dataPath],
		DataLocalPath:  values[dataLocalPath],
		CompressType:   values[compressType],
		LockPath:       values[lockPath],
		RepoType:       values[repoType],
		RepoPath:       values[repoPath],
		ExpireAuto:     values[expireAuto] == "true",
	}
	if c.SpoolLocalPath == "" {
		c.SpoolLocalPath = c.SpoolPath
	}
	if c.DataLocalPath == "" {
		c.DataLocalPath = c.DataPath
	}
	if err := c.LogLevel.UnmarshalText([]byte(values[logLevel])); err != nil {
		return nil, fmt.Errorf("%s: %w", logLevel, err)
	}
	var err error
	if c.SQLDSN, err = parseDSN(values[sqlDSN]); err != nil {
		return nil, fmt.Errorf("%s: %w", sqlDSN, err)
	}
	if count := values[retentionFull]; count != "" {
		if c.RetentionFull, err = parseCount(count); err != nil {
			return nil, fmt.Errorf("%s: %w", retentionFull, err)
		}
	}
	return c, nil
}
