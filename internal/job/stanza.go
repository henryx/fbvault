// Package job runs the commands that work on a stanza.
package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
)

// Checker is what CreateStanza needs of the Firebird side of a stanza.
type Checker interface {
	Version(ctx context.Context) (string, error)
	// Check checks that the server and FBVault can exchange files.
	Check(ctx context.Context) error
}

// Firebird is what the jobs need of the Firebird side of a stanza: the server,
// the spool folder and the files of the databases, which may be on another
// host. The errors for which firebird.Refused is true, and firebird.ErrNoBase,
// must stay so.
type Firebird interface {
	HistoryServer
	Checker
	Source

	// Receive stores a backup whose data write writes, and returns a name for
	// the methods below. If write fails, it stores nothing.
	Receive(ctx context.Context, logical bool, write func(io.Writer) error) (name string, err error)
	Header(ctx context.Context, name string) (firebird.BackupHeader, error)
	// Restore restores a database from a chain of backups, the full one first,
	// and Import from a logical one.
	Restore(ctx context.Context, database string, names ...string) error
	Import(ctx context.Context, database, name string) error
	Discard(ctx context.Context, name string) error
}

// Source is what Backup needs of the Firebird side of a stanza. If a file is
// storage.Compressed, it is as the setting compress-type says.
type Source interface {
	Unlocker
	Version(ctx context.Context) (string, error)
	// Clean deletes the files that a killed command left.
	Clean(ctx context.Context) error
	// Backup makes a backup of a level of a database, and Export a logical one.
	// Closing the file deletes it.
	Backup(ctx context.Context, database string, level int) (firebird.File, error)
	Export(ctx context.Context, database string) (firebird.File, error)
	// LockDatabase fails if the server stops answering.
	LockDatabase(ctx context.Context, database string) error
}

// Unlocker is what Unlock needs of the Firebird side of a stanza.
type Unlocker interface {
	// Database describes a database, and OpenDatabase opens its file, which
	// doesn't change while the database is locked. The path in the description
	// must be one that Database returned: over a network, check it.
	Database(ctx context.Context, database string) (firebird.Database, error)
	OpenDatabase(ctx context.Context, database firebird.Database) (firebird.File, error)
	// UnlockDatabase fails if the server stops answering.
	UnlockDatabase(ctx context.Context, database string) error
}

// CreateStanza checks the server and the spool folder of a stanza, then creates
// its folders in the repository. If they exist it keeps the backups they have.
func CreateStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, fb Checker) (err error) {
	repository := repo.New(cfg.RepoPath)
	if cfg.LockPath == "" {
		// The lock would create it too, but without a sync.
		if err := repository.CreateLockFolder(ctx); err != nil {
			return err
		}
	}
	held, err := lockStanza(logger, cfg, repository, "stanza-create")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()

	version, err := fb.Version(ctx)
	if err != nil {
		return err
	}
	logger.Debug("connected to the server", "version", version)
	if err := fb.Check(ctx); err != nil {
		return err
	}
	if err := repository.CreateStanza(ctx, cfg.Stanza); err != nil {
		return err
	}
	logger.Info("stanza created", "stanza", cfg.Stanza, "server", version, "repo-path", cfg.RepoPath)
	return nil
}

// lockStanza locks a stanza for a command. If another one has the lock, the
// error is lock.ErrLocked and says which.
func lockStanza(logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (*lock.Lock, error) {
	path := lockPath(cfg, repository)
	held, err := lock.Acquire(path)
	if errors.Is(err, lock.ErrLocked) {
		owner, ownerErr := lock.OwnerOf(path)
		if ownerErr == nil && owner.PID != 0 {
			err = fmt.Errorf("%w: %s on the host %s, PID %d", err, owner.Command, owner.Host, owner.PID)
		}
		err = errors.Join(err, ownerErr)
	}
	if err != nil {
		return nil, fmt.Errorf("stanza %s: %w", cfg.Stanza, err)
	}
	host, err := os.Hostname()
	if err == nil {
		err = held.SetOwner(lock.Owner{Command: command, Host: host, PID: os.Getpid()})
	}
	if err != nil {
		// Only stanza-unlock needs it, and delete must work on a full disk.
		logger.Warn("can't record which command locks the stanza", "error", err)
	}
	return held, nil
}

func lockPath(cfg *config.Config, repository *repo.Repo) string {
	folder := cfg.LockPath
	if folder == "" {
		folder = repository.LockFolder()
	}
	return filepath.Join(folder, cfg.Stanza+".lock")
}
