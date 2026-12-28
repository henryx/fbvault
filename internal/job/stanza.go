// Package job runs the commands that work on a stanza.
package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
)

// Server is what the jobs need of a Firebird server. The paths are those of the
// server.
type Server interface {
	Version(ctx context.Context) (string, error)
	// Backup makes a backup of a level of a database in a new file.
	Backup(ctx context.Context, database, file string, level int) error
	Restore(ctx context.Context, database string, backups ...string) error
	// Export makes a logical backup of a database in a new file, and Import
	// restores it.
	Export(ctx context.Context, database, file string) error
	Import(ctx context.Context, database, file string) error
	// Database describes a database. While it is locked its file doesn't change.
	Database(ctx context.Context, database string) (firebird.Database, error)
	LockDatabase(ctx context.Context, database string) error
	UnlockDatabase(ctx context.Context, database string) error
}

// CreateStanza checks the server and the spool folder of a stanza, then creates
// its folders in the repository. If they exist it keeps the backups they have.
func CreateStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, server Server) (err error) {
	repository := repo.New(cfg.RepoPath)
	held, err := lockStanza(cfg, repository)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()

	version, err := server.Version(ctx)
	if err != nil {
		return err
	}
	logger.Debug("connected to the server", "version", version)
	if err := newSpool(cfg).check(ctx, server); err != nil {
		return err
	}
	if err := repository.CreateStanza(cfg.Stanza); err != nil {
		return err
	}
	logger.Info("stanza created", "stanza", cfg.Stanza, "server", version, "repo-path", cfg.RepoPath)
	return nil
}

func lockStanza(cfg *config.Config, repository *repo.Repo) (*lock.Lock, error) {
	folder := cfg.LockPath
	if folder == "" {
		folder = repository.LockFolder()
	}
	held, err := lock.Acquire(filepath.Join(folder, cfg.Stanza+".lock"))
	if err != nil {
		return nil, fmt.Errorf("stanza %s: %w", cfg.Stanza, err)
	}
	return held, nil
}
