package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/alecthomas/kong"

	"fbvault/internal/agent"
	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/job"
	"fbvault/internal/local"
	"fbvault/internal/repo"
)

var (
	errUnknownCommand = errors.New("unknown command")
	errTypeOfMode     = errors.New("--type is only for the mode physical")
	errSetWithoutDB   = errors.New("--set needs --db")
	errTimeout        = errors.New("wrong --timeout")
)

// buildVersion is the version of the binary, as a type that kong can pass to
// the commands.
type buildVersion string

// cli is the command line. The short form of a flag is uppercase if the flag is
// global and lowercase if it belongs to a command; only -h is an exception.
type cli struct {
	Config   string `short:"C" placeholder:"FILE" help:"Configuration file (default: ${config_default})."`
	LogLevel string `short:"V" placeholder:"LEVEL" help:"How much to log: debug, info, warn or error (default: ${log_level_default})."`
	settings

	Backup       backupCmd       `cmd:"" help:"Back up a database."`
	Restore      restoreCmd      `cmd:"" help:"Restore a database from its backup chain, to the latest backup or a chosen one."`
	List         listCmd         `cmd:"" help:"List the backups in the repository."`
	Info         infoCmd         `cmd:"" help:"Show the backup history that Firebird keeps for a database."`
	Verify       verifyCmd       `cmd:"" help:"Check that the backups in the repository are not damaged."`
	Status       statusCmd       `cmd:"" help:"Show the running backup or restore, and the last ones."`
	Cancel       cancelCmd       `cmd:"" help:"Cancel the running backup or restore."`
	Delete       deleteCmd       `cmd:"" help:"Delete a backup from the repository."`
	Expire       expireCmd       `cmd:"" help:"Delete the backups that the retention setting doesn't keep."`
	StanzaCreate stanzaCreateCmd `cmd:"" help:"Create the stanza of a Firebird server in the repository."`
	StanzaUnlock stanzaUnlockCmd `cmd:"" help:"Free a stanza that a stuck command keeps locked."`
	Agent        agentCmd        `cmd:"" help:"Let the machine of the repository back up the Firebird server of this one, and restore it if allowed."`
	Version      versionCmd      `cmd:"" help:"Print the FBVault version."`
	Help         helpCmd         `cmd:"" help:"Print the commands, or the flags of one command."`
}

// settings are the global flags that choose a stanza and replace its settings.
// Package config checks their values, as it does for the other sources.
type settings struct {
	Stanza             string `short:"N" placeholder:"NAME" help:"The stanza: a name for the Firebird server."`
	SQLDSN             string `name:"sql-dsn" short:"D" placeholder:"USER@HOST[:PORT]" help:"The Firebird server (default port: 3050)."`
	SQLPassword        string `name:"sql-password" short:"W" placeholder:"PASSWORD" help:"The password of the Firebird user. Other users of the host can see it: prefer the configuration file."`
	SQLDSNEncrypt      string `name:"sql-dsn-encrypt" short:"Q" placeholder:"MODE" help:"Whether to encrypt the connections to the Firebird server: enabled, if the server can; or required, which refuses the others (default: ${sql_dsn_encrypt_default})."`
	SpoolPath          string `short:"P" placeholder:"PATH" help:"The spool folder, as the Firebird server sees it."`
	SpoolLocalPath     string `short:"L" placeholder:"PATH" help:"The spool folder, as FBVault sees it (default: the one of --spool-path)."`
	Mode               string `short:"M" placeholder:"MODE" help:"How to make backups: physical, with nbackup; logical, with gbak; or archive, a copy of the database file (default: ${mode_default})."`
	DataPath           string `short:"A" placeholder:"PATH" help:"For archive backups: the folder of the databases, as the Firebird server sees it (default: the paths are the same for both)."`
	DataLocalPath      string `short:"B" placeholder:"PATH" help:"For archive backups: the same folder, as FBVault sees it (default: the one of --data-path)."`
	CompressType       string `short:"Z" placeholder:"TYPE" help:"How to compress backups: zst, gz or none (default: ${compress_type_default})."`
	LockPath           string `short:"X" placeholder:"PATH" help:"A folder for the stanza lock (default: in the repository)."`
	RepoType           string `short:"T" placeholder:"TYPE" help:"Where the repository is: local, a folder; s3, a bucket of Amazon S3 or of a compatible server; or sftp, a folder on an SFTP server (default: ${repo_type_default})."`
	RepoPath           string `short:"R" placeholder:"PATH" help:"The repository folder (default: ${repo_path_default}; with sftp, none); with s3, the prefix of the objects in the bucket (default: /)."`
	RepoS3Bucket       string `name:"repo-s3-bucket" placeholder:"NAME" help:"The bucket, which must exist."`
	RepoS3Endpoint     string `name:"repo-s3-endpoint" placeholder:"URL" help:"The S3 server, as https://HOST[:PORT] (default: that of Amazon S3 for the region)."`
	RepoS3Region       string `name:"repo-s3-region" placeholder:"REGION" help:"The region of the bucket."`
	RepoS3URIStyle     string `name:"repo-s3-uri-style" placeholder:"STYLE" help:"Where the URLs have the bucket: host, or path, which compatible servers usually need (default: ${repo_s3_uri_style_default})."`
	RepoS3Key          string `name:"repo-s3-key" placeholder:"KEY" help:"The access key."`
	RepoS3KeySecret    string `name:"repo-s3-key-secret" placeholder:"SECRET" help:"The secret key. Other users of the host can see it: prefer the configuration file."`
	RepoS3CAFile       string `name:"repo-s3-ca-file" placeholder:"FILE" help:"The CA that signs the certificate of the S3 server (default: those of the system)."`
	RepoS3VerifyTLS    bool   `name:"repo-s3-verify-tls" help:"Whether to check the certificate of the S3 server; =false is not safe (default: ${repo_s3_verify_tls_default})."`
	RepoSFTPHost       string `name:"repo-sftp-host" placeholder:"HOST" help:"The SFTP server."`
	RepoSFTPPort       string `name:"repo-sftp-port" placeholder:"PORT" help:"The port of the SFTP server (default: ${repo_sftp_port_default})."`
	RepoSFTPUser       string `name:"repo-sftp-user" placeholder:"NAME" help:"The user to log in to the SFTP server as."`
	RepoSFTPKeyFile    string `name:"repo-sftp-private-key-file" placeholder:"FILE" help:"The private key of that user."`
	RepoSFTPPassphrase string `name:"repo-sftp-private-key-passphrase" placeholder:"SECRET" help:"The passphrase of the private key, if it has one. Other users of the host can see it: prefer the configuration file."`
	RepoSFTPKnownHosts string `name:"repo-sftp-known-hosts-file" placeholder:"FILE" help:"The accepted keys of the SFTP server, in the format of OpenSSH."`
	RepoRetentionFull  string `short:"F" placeholder:"N" help:"How many full backups of each database expire keeps in each mode, with those based on them (default: all)."`
	RepoExpireAuto     bool   `short:"E" help:"After each backup, expire the old ones of its database."`
	StanzaKey          string `short:"K" placeholder:"KEY" help:"The key that the stanza has here and in the file of its agent. Other users of the host can see it: prefer the configuration file."`
	AgentAddress       string `short:"H" placeholder:"ADDRESS" help:"The agent on the machine of the Firebird server (default: none, FBVault uses the server itself)."`
	AgentPort          string `short:"O" placeholder:"PORT" help:"The port of the agent (default: ${agent_port_default})."`
	AgentCAFile        string `name:"agent-ca-file" short:"S" placeholder:"FILE" help:"The CA that signs the certificate of the agent."`
	AgentCertFile      string `short:"I" placeholder:"FILE" help:"The certificate of this machine, for the agent."`
	AgentKeyFile       string `short:"Y" placeholder:"FILE" help:"The key of that certificate."`
}

type backupCmd struct {
	DB   string `name:"db" short:"d" required:"" placeholder:"NAME" help:"The database: an alias in the server's databases.conf, or its path on the server."`
	Type string `short:"t" placeholder:"TYPE" enum:"full,diff,incr" default:"diff" help:"The type of a physical backup: full, diff or incr (default: ${default})."`
}

// Run is called by kong.
func (b *backupCmd) Run(ctx context.Context, parsed *kong.Context, logger *slog.Logger, cfg *config.Config) error {
	backupType := b.Type
	if cfg.Mode != repo.Physical {
		// Not the default, but on the command line.
		if slices.ContainsFunc(parsed.Path, func(p *kong.Path) bool { return p.Flag != nil && p.Flag.Name == "type" }) {
			return fmt.Errorf("%w: a %s backup is always complete", errTypeOfMode, cfg.Mode)
		}
		backupType = repo.Full
	}
	fb, err := newFirebird(ctx, logger, cfg)
	if err != nil {
		return err
	}
	return job.Backup(ctx, logger, cfg, fb, b.DB, backupType)
}

type restoreCmd struct {
	DB        string `name:"db" short:"d" required:"" placeholder:"NAME" help:"The database, as it was named in the backup."`
	Set       string `short:"s" placeholder:"ID" help:"The backup to restore (default: the latest, of any mode)."`
	Target    string `short:"t" placeholder:"PATH" help:"Where the server creates the database (default: its original path)."`
	ListFiles bool   `short:"f" help:"Print the files of the backup chain, and restore nothing."`
}

// Run is called by kong.
func (r *restoreCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config, stdout io.Writer) error {
	if r.ListFiles {
		return job.ListFiles(ctx, cfg, stdout, r.DB, r.Set)
	}
	fb, err := newFirebird(ctx, logger, cfg)
	if err != nil {
		return err
	}
	if remote, ok := fb.(*agent.Client); ok {
		if err := remote.AllowsRestores(ctx); err != nil {
			return err
		}
	}
	return job.Restore(ctx, logger, cfg, fb, r.DB, r.Set, r.Target)
}

type listCmd struct {
	DB string `name:"db" short:"d" placeholder:"NAME" help:"Only the backups of this database, as it was named in the backup (default: all)."`
	outputFlag
}

// Run is called by kong.
func (l *listCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config, stdout io.Writer) error {
	backups, err := job.List(ctx, logger, cfg, l.DB)
	if err != nil {
		return err
	}
	return printBackups(stdout, l.Output, backups)
}

type infoCmd struct {
	Database string `arg:"" help:"The database: an alias or its path on the server, as it was named in the backup."`
	outputFlag
}

// Run is called by kong.
func (i *infoCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config, stdout io.Writer) error {
	fb, err := newFirebird(ctx, logger, cfg)
	if err != nil {
		return err
	}
	history, err := job.History(ctx, logger, cfg, fb, i.Database)
	if err != nil {
		return err
	}
	return printHistory(stdout, i.Output, history)
}

type verifyCmd struct {
	DB  string `name:"db" short:"d" placeholder:"NAME" help:"Only the backups of this database, as it was named in the backup (default: all)."`
	Set string `short:"s" placeholder:"ID" help:"Only this backup of the database, and those it needs."`
	outputFlag
}

// Run is called by kong.
func (v *verifyCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config, stdout io.Writer) error {
	if v.Set != "" && v.DB == "" {
		return errSetWithoutDB
	}
	results, err := job.Verify(ctx, logger, cfg, v.DB, v.Set)
	if err != nil {
		return err
	}
	if err := printVerifications(stdout, v.Output, results); err != nil {
		return err
	}
	return verifyError(results)
}

// verifyError returns the error of results that are not all good.
func verifyError(results []job.Verification) error {
	bad, unreadable := 0, 0
	for _, r := range results {
		switch r.Result {
		case job.VerifyOK:
		case job.VerifyUnreadable:
			unreadable++
		default:
			bad++
		}
	}
	var problems []string
	if bad > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d backups can't be restored", bad, len(results)))
	}
	if unreadable > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d backups could not be read, or need one that could not, and may be good", unreadable, len(results)))
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

type statusCmd struct {
	outputFlag
}

// Run is called by kong.
func (s *statusCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config, stdout io.Writer) error {
	jobs, err := job.Status(ctx, logger, cfg)
	if err != nil {
		return err
	}
	return printJobs(stdout, s.Output, jobs, time.Now())
}

type cancelCmd struct{}

// Run is called by kong.
func (*cancelCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config) error {
	return job.Cancel(ctx, logger, cfg)
}

type deleteCmd struct {
	DB      string `name:"db" short:"d" required:"" placeholder:"NAME" help:"The database, as it was named in the backup."`
	Set     string `short:"s" required:"" placeholder:"ID" help:"The backup to delete."`
	Cascade bool   `short:"c" help:"Delete also the backups that need it."`
}

// Run is called by kong.
func (d *deleteCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config) error {
	return job.Delete(ctx, logger, cfg, d.DB, d.Set, d.Cascade)
}

type expireCmd struct {
	DB     string `name:"db" short:"d" placeholder:"NAME" help:"Only the backups of this database, as it was named in the backup (default: all)."`
	DryRun bool   `short:"n" help:"Print the backups it would delete, and delete nothing."`
}

// Run is called by kong.
func (e *expireCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config, stdout io.Writer) error {
	if !e.DryRun {
		return job.Expire(ctx, logger, cfg, e.DB)
	}
	backups, err := job.ListExpired(ctx, cfg, e.DB)
	if err != nil && repo.DamagedIn(err) == nil {
		return err
	}
	return errors.Join(err, printBackups(stdout, "text", backups))
}

type stanzaCreateCmd struct{}

// Run is called by kong.
func (*stanzaCreateCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config) error {
	fb, err := newFirebird(ctx, logger, cfg)
	if err != nil {
		return err
	}
	return job.CreateStanza(ctx, logger, cfg, fb)
}

// unlockTimeout is how long stanza-unlock waits before it kills a command.
const unlockTimeout = 30 * time.Second

type stanzaUnlockCmd struct {
	Force   bool           `short:"f" help:"End the command that holds the lock."`
	Timeout *time.Duration `short:"t" placeholder:"DURATION" help:"With --force: how long to wait before killing the command, such as 45s or 10m (default: 30s)."`
}

// Run is called by kong.
func (s *stanzaUnlockCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.Config) error {
	timeout := unlockTimeout
	if s.Timeout != nil {
		timeout = *s.Timeout
		if !s.Force {
			return fmt.Errorf("%w: it needs --force", errTimeout)
		}
		if timeout < 0 {
			return fmt.Errorf("%w: it must not be negative", errTimeout)
		}
	}
	fb, err := newFirebird(ctx, logger, cfg)
	if err != nil {
		return err
	}
	return job.Unlock(ctx, logger, cfg, fb, s.Force, timeout)
}

// newFirebird returns the Firebird side of a stanza: that of its agent, if it
// has one.
func newFirebird(ctx context.Context, logger *slog.Logger, cfg *config.Config) (job.Firebird, error) {
	if cfg.Agent != nil {
		return connectAgent(ctx, cfg)
	}
	return newLocal(logger, cfg), nil
}

// connectAgent returns a client of the agent of a stanza. The end of the
// command closes its connection.
func connectAgent(ctx context.Context, cfg *config.Config) (*agent.Client, error) {
	client, err := agent.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	if err := client.Connect(ctx); err != nil {
		return nil, err
	}
	return client, nil
}

// newLocal returns the Firebird side of a stanza without an agent, or of one
// that this agent serves.
func newLocal(logger *slog.Logger, cfg *config.Config) *local.Firebird {
	server := firebird.New(cfg.SQLDSN.Address(), cfg.SQLDSN.User, string(cfg.SQLPassword), cfg.SQLDSNEncrypt == config.EncryptionRequired)
	return local.New(logger, cfg, server)
}

// agentCmd has the settings of the agent as its flags. Package config reads
// them, as it does with the global ones.
type agentCmd struct {
	TLSAgentAddress  string `name:"tls-agent-address" short:"a" placeholder:"ADDRESS" help:"The address to listen on (default: ${tls_agent_address_default})."`
	TLSAgentPort     string `name:"tls-agent-port" short:"p" placeholder:"PORT" help:"The port to listen on (default: ${tls_agent_port_default})."`
	TLSAgentCAFile   string `name:"tls-agent-ca-file" short:"s" placeholder:"FILE" help:"The CA that signs the certificate of the repository machine."`
	TLSAgentCertFile string `name:"tls-agent-cert-file" short:"i" placeholder:"FILE" help:"The certificate of the agent."`
	TLSAgentKeyFile  string `name:"tls-agent-key-file" short:"y" placeholder:"FILE" help:"The key of that certificate."`
}

// Run is called by kong.
func (*agentCmd) Run(ctx context.Context, logger *slog.Logger, cfg *config.AgentConfig) error {
	return agent.NewServer(logger, cfg, func(stanza *config.Config) agent.Firebird {
		return newLocal(logger.With("stanza", stanza.Stanza), stanza)
	}).Run(ctx)
}

type versionCmd struct{}

// Run is called by kong.
func (*versionCmd) Run(stdout io.Writer, version buildVersion) error {
	if _, err := fmt.Fprintf(stdout, "fbvault %s\n", version); err != nil {
		return fmt.Errorf("print the version: %w", err)
	}
	return nil
}

type helpCmd struct {
	Command string `arg:"" optional:"" help:"The command to print the flags of."`
}

// Run is called by kong.
func (h *helpCmd) Run(parser *kong.Kong) error {
	var args []string
	if h.Command != "" {
		args = []string{h.Command}
	}
	ctx, err := kong.Trace(parser, args)
	if err != nil {
		return fmt.Errorf("find the command: %w", err)
	}
	if h.Command != "" && (ctx.Error != nil || ctx.Selected() == nil) {
		return fmt.Errorf("%w: %s", errUnknownCommand, h.Command)
	}
	if err := ctx.PrintUsage(false); err != nil {
		return fmt.Errorf("print the help: %w", err)
	}
	return nil
}
