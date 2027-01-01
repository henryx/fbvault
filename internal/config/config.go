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

	"fbvault/internal/s3"
)

// DefaultFile is the configuration file read when no other is named.
const DefaultFile = "/etc/fbvault/fbvault.toml"

const defaultPort = 3050

// The values of the setting sql-dsn-encrypt.
const (
	EncryptionEnabled  = "enabled"  // encrypt if the server can
	EncryptionRequired = "required" // refuse a connection that is not encrypted
)

// Config holds the settings of the chosen stanza.
type Config struct {
	LogLevel       slog.Level
	Stanza         string
	StanzaKey      Secret    // that the machine of the repository and the agent share
	Agent          *Endpoint // the agent of the stanza; nil: FBVault uses the server itself
	AllowRestore   bool      // whether an agent accepts restores; only in AgentConfig
	SQLDSN         DSN
	SQLPassword    Secret
	SQLDSNEncrypt  string // EncryptionEnabled or EncryptionRequired; of an agent, empty: enabled
	SpoolPath      string // as the Firebird server sees it
	SpoolLocalPath string // as FBVault sees it
	Mode           string // how to make backups: physical, logical or archive
	DataPath       string // the folder of the databases, as the server sees it; empty: the paths are the same
	DataLocalPath  string // the same folder, as FBVault sees it
	CompressType   string
	LockPath       string // empty: in the repository
	RepoType       string
	RepoPath       string // a folder, with RepoSFTP on the server, or with RepoS3 the prefix of the objects
	S3             *S3    // nil if the repository is not in a bucket
	SFTP           *SFTP  // nil if the repository is not on an SFTP server
	RetentionFull  int    // how many full backups of a database to keep; 0: all
	ExpireAuto     bool   // expire the old backups after each backup
}

// LogValue returns the settings to log, without the password and the key.
func (c *Config) LogValue() slog.Value {
	attrs := []slog.Attr{
		slog.String("stanza", c.Stanza),
		slog.String("sql-dsn", c.SQLDSN.String()),
		slog.String("sql-dsn-encrypt", c.SQLDSNEncrypt),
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
	}
	if c.S3 != nil {
		attrs = append(attrs, c.S3.logAttrs()...)
	}
	if c.SFTP != nil {
		attrs = append(attrs, c.SFTP.logAttrs()...)
	}
	if c.Agent != nil {
		attrs = append(attrs, c.Agent.logAttrs("agent-")...)
	}
	return slog.GroupValue(attrs...)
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

// String returns the DSN as user@host:port, or nothing if there is none.
func (d DSN) String() string {
	if d == (DSN{}) {
		return ""
	}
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
	fallback string             // the default
	served   bool               // of a stanza that an agent serves, in the file of the agent
	fileOnly bool               // it has no flag and no variable
	number   bool               // a number in the file, rather than a string
	boolean  bool               // true or false in the file, without quotes
	check    func(string) error // nil: any value but an empty one
}

const (
	logLevel       = "log-level"
	stanza         = "stanza"
	sqlDSN         = "sql-dsn"
	sqlPassword    = "sql-password" //nolint:gosec // the name of the setting
	sqlDSNEncrypt  = "sql-dsn-encrypt"
	spoolPath      = "spool-path"
	spoolLocalPath = "spool-local-path"
	mode           = "mode"
	dataPath       = "data-path"
	dataLocalPath  = "data-local-path"
	compressType   = "compress-type"
	lockPath       = "lock-path"
	repoType       = "repo-type"
	repoPath       = "repo-path"
	s3Bucket       = "repo-s3-bucket"
	s3Endpoint     = "repo-s3-endpoint"
	s3Region       = "repo-s3-region"
	s3URIStyle     = "repo-s3-uri-style"
	s3Key          = "repo-s3-key"
	s3KeySecret    = "repo-s3-key-secret" //nolint:gosec // the name of the setting
	s3CAFile       = "repo-s3-ca-file"
	s3VerifyTLS    = "repo-s3-verify-tls"
	sftpHost       = "repo-sftp-host"
	sftpPort       = "repo-sftp-port"
	sftpUser       = "repo-sftp-user"
	sftpKeyFile    = "repo-sftp-private-key-file"
	sftpPassphrase = "repo-sftp-private-key-passphrase" //nolint:gosec // the name of the setting
	sftpKnownHosts = "repo-sftp-known-hosts-file"
	retentionFull  = "repo-retention-full"
	expireAuto     = "repo-expire-auto"
	stanzaKey      = "stanza-key"
	allowRestore   = "allow-restore"
	agentAddress   = "agent-address"
	agentPort      = "agent-port"
	agentCAFile    = "agent-ca-file"
	agentCertFile  = "agent-cert-file"
	agentKeyFile   = "agent-key-file"

	tlsAgentAddress  = "tls-agent-address"
	tlsAgentPort     = "tls-agent-port"
	tlsAgentCAFile   = "tls-agent-ca-file"
	tlsAgentCertFile = "tls-agent-cert-file"
	tlsAgentKeyFile  = "tls-agent-key-file"

	defaultAgentPort = "8050"
)

// settings returns the settings of the log and of a stanza, in the order of the
// README.
func settings() []setting {
	return []setting{
		{name: logLevel, fallback: "info", check: oneOf("debug", "info", "warn", "error")},
		{name: stanza, check: checkStanza},
		{name: sqlDSN, served: true, check: func(s string) error { _, err := parseDSN(s); return err }},
		{name: sqlPassword, served: true, check: func(string) error { return nil }},
		{name: sqlDSNEncrypt, served: true, fallback: EncryptionEnabled, check: oneOf(EncryptionEnabled, EncryptionRequired)},
		{name: spoolPath, served: true},
		{name: spoolLocalPath, served: true},
		{name: mode, fallback: "physical", check: oneOf("physical", "logical", "archive")},
		{name: dataPath, served: true},
		{name: dataLocalPath, served: true},
		{name: compressType, fallback: "none", check: oneOf("zst", "gz", "none")},
		{name: lockPath},
		{name: repoType, fallback: RepoLocal, check: oneOf(RepoLocal, RepoS3, RepoSFTP)},
		{name: repoPath, fallback: "/var/lib/fbvault"},
		{name: s3Bucket, check: checkBucket},
		{name: s3Endpoint, check: func(s string) error { _, err := s3.ParseEndpoint(s); return err }},
		{name: s3Region, check: checkRegion},
		{name: s3URIStyle, fallback: s3.HostStyle, check: oneOf(s3.HostStyle, s3.PathStyle)},
		{name: s3Key},
		{name: s3KeySecret},
		{name: s3CAFile},
		{name: s3VerifyTLS, fallback: "true", boolean: true, check: oneOf("true", "false")},
		{name: sftpHost, check: checkHost},
		{name: sftpPort, fallback: "22", number: true, check: checkPort},
		{name: sftpUser},
		{name: sftpKeyFile},
		{name: sftpPassphrase},
		{name: sftpKnownHosts},
		{name: retentionFull, number: true, check: func(s string) error { _, err := parseCount(s); return err }},
		{name: expireAuto, fallback: "false", boolean: true, check: oneOf("true", "false")},
		{name: stanzaKey, served: true, check: checkKey},
		{name: allowRestore, served: true, fileOnly: true, boolean: true, check: oneOf("true", "false")},
		{name: agentAddress, check: checkHost},
		{name: agentPort, fallback: defaultAgentPort, number: true, check: checkPort},
		{name: agentCAFile},
		{name: agentCertFile},
		{name: agentKeyFile},
	}
}

// agentSettings returns the settings of the command agent itself.
func agentSettings() []setting {
	return []setting{
		{name: tlsAgentAddress, fallback: "localhost", check: checkHost},
		{name: tlsAgentPort, fallback: defaultAgentPort, number: true, check: checkPort},
		{name: tlsAgentCAFile},
		{name: tlsAgentCertFile},
		{name: tlsAgentKeyFile},
	}
}

func allSettings() []setting { return append(settings(), agentSettings()...) }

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
	for _, s := range allSettings() {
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
	for _, s := range allSettings() {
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

// Uses tells which settings of the stanza a command needs, besides its name.
type Uses int

// What a command uses.
const (
	UsesRepository Uses = iota // only the repository
	UsesServer                 // also the server, or the agent
	UsesFiles                  // also the files that the server and FBVault share, or the agent
)

// Load reads the settings of a command. The first source that has a setting
// wins: flags, environment variables, configuration file, default.
func Load(ctx context.Context, src Sources, uses Uses) (*Config, error) {
	if err := CheckFlags(src.Flags); err != nil {
		return nil, err
	}
	all := settings()
	given, err := flagsAndVariables(all, src)
	if err != nil {
		return nil, err
	}
	file, err := readFile(ctx, src.File)
	if err != nil {
		return nil, err
	}
	fromFile, err := file.stanza(given[stanza])
	if err != nil {
		return nil, file.wrap(err)
	}
	from := origins(all, src, given, fromFile)
	if err := checkSides(from); err != nil {
		return nil, err
	}
	values := merge(all, given, fromFile)
	if err := checkRepoType(values, from); err != nil {
		return nil, err
	}
	names := needed(uses, values[agentAddress] != "")
	switch values[repoType] {
	case RepoS3:
		names = append(names, s3Bucket, s3Region, s3Key, s3KeySecret)
	case RepoSFTP:
		names = append(names, repoPath, sftpHost, sftpUser, sftpKeyFile, sftpKnownHosts)
	}
	if err := checkMissing(values, names...); err != nil {
		return nil, err
	}
	return build(values)
}

// needed returns the settings that a command needs.
func needed(uses Uses, hasAgent bool) []string {
	names := []string{stanza}
	switch {
	case uses == UsesRepository:
	case hasAgent:
		names = append(names, stanzaKey, agentCAFile, agentCertFile, agentKeyFile)
	case uses == UsesFiles:
		names = append(names, sqlDSN, spoolPath)
	default:
		names = append(names, sqlDSN)
	}
	return names
}

// flagsAndVariables returns the values of settings in the flags, already
// checked, and in the environment.
func flagsAndVariables(of []setting, src Sources) (map[string]string, error) {
	// Flags replace variables below; a wrong variable is an error even so.
	values := make(map[string]string)
	for _, s := range of {
		if s.fileOnly {
			continue
		}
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
	return values, nil
}

// origins tells, for errors, where each setting that a source has comes from.
func origins(of []setting, src Sources, given, fromFile map[string]string) map[string]string {
	from := make(map[string]string)
	for _, s := range of {
		if _, ok := src.Flags[s.name]; ok {
			from[s.name] = "--" + s.name
		} else if _, ok := given[s.name]; ok {
			from[s.name] = s.variable()
		} else if _, ok := fromFile[s.name]; ok {
			from[s.name] = s.name + " in the configuration file"
		}
	}
	return from
}

// merge returns the values of settings: those given, then those of the file,
// then the defaults. It leaves out those that have none.
func merge(of []setting, given, fromFile map[string]string) map[string]string {
	values := make(map[string]string)
	for _, s := range of {
		if value, ok := given[s.name]; ok {
			values[s.name] = value
		} else if value, ok := fromFile[s.name]; ok {
			values[s.name] = value
		} else if s.fallback != "" {
			values[s.name] = s.fallback
		}
	}
	return values
}

// checkMissing returns an ErrMissing with the names that have no value.
func checkMissing(values map[string]string, names ...string) error {
	missing := slices.DeleteFunc(names, func(name string) bool { _, ok := values[name]; return ok })
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrMissing, strings.Join(missing, ", "))
	}
	return nil
}

// build makes a Config of checked values, some of which may be missing.
func build(values map[string]string) (*Config, error) {
	c := &Config{
		Stanza:         values[stanza],
		StanzaKey:      Secret(values[stanzaKey]),
		AllowRestore:   values[allowRestore] == "true",
		SQLPassword:    Secret(values[sqlPassword]),
		SQLDSNEncrypt:  values[sqlDSNEncrypt],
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
	if c.RepoType == RepoS3 {
		c.S3 = buildS3(values)
	}
	var err error
	if c.RepoType == RepoSFTP {
		if c.SFTP, err = buildSFTP(values); err != nil {
			return nil, err
		}
	}
	if dsn := values[sqlDSN]; dsn != "" {
		if c.SQLDSN, err = parseDSN(dsn); err != nil {
			return nil, fmt.Errorf("%s: %w", sqlDSN, err)
		}
	}
	if values[agentAddress] != "" {
		agent, err := buildEndpoint(values, "agent-")
		if err != nil {
			return nil, err
		}
		c.Agent = &agent
	}
	if count := values[retentionFull]; count != "" {
		if c.RetentionFull, err = parseCount(count); err != nil {
			return nil, fmt.Errorf("%s: %w", retentionFull, err)
		}
	}
	return c, nil
}
