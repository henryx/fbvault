// Package job runs the commands that work on a stanza.
package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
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

	Room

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

// Room is what a restore needs to know of the spool folder before it copies the
// backups there.
type Room interface {
	// FreeSpace returns how many bytes are free, if it is known.
	FreeSpace(ctx context.Context) (bytes int64, known bool, err error)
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

// CreateStanza checks the server and the spool folder of a stanza, and that the
// repository can keep its lock, then creates its folders in the repository. If
// they exist it keeps the backups they have.
func CreateStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, fb Checker) (err error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	if !onServer(cfg) && cfg.LockPath == "" {
		// The lock would create it too, but without a sync.
		if err := repository.CreateLockFolder(ctx); err != nil {
			return err
		}
	}
	if lockOnServer(cfg) {
		err := repository.CheckLock(ctx)
		if errors.Is(err, repo.ErrNoConditions) {
			err = fmt.Errorf("%w; with lock-path the lock is a local file instead, which protects only from the commands that use the same folder", err)
		}
		if err != nil {
			return err
		}
	}
	ctx, release, err := lockStanza(ctx, logger, cfg, repository, "stanza-create")
	if err != nil {
		return err
	}
	defer func() { err = release(err) }()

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
	logger.Info("stanza created", "stanza", cfg.Stanza, "server", version, "repository", repositoryName(cfg))
	return nil
}
