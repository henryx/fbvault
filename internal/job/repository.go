package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"fbvault/internal/config"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
)

// openRepository returns the repository of the settings.
func openRepository(cfg *config.Config) (*repo.Repo, error) {
	if cfg.S3 != nil {
		return nil, errors.New("a repository on S3 is not supported yet")
	}
	return repo.New(cfg.RepoPath), nil
}

// lockStanza locks a stanza for a command. If another one has the lock, the
// error is lock.ErrLocked and says which. The context that it returns is done
// also if the command loses the lock. The caller must call the function at the
// end, and join its error.
func lockStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (context.Context, func() error, error) {
	held, err := acquireStanza(logger, cfg, repository, command)
	if err != nil {
		return nil, nil, err
	}
	guarded, cancel := held.Guard(ctx)
	return guarded, func() error {
		cancel()
		return held.Release(ctx)
	}, nil
}

func acquireStanza(logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (repo.Lock, error) {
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
	return repo.FileLock{Lock: held}, nil
}

// lockPath returns the path of the lock of the stanza, which is a file.
func lockPath(cfg *config.Config, repository *repo.Repo) string {
	folder := cfg.LockPath
	if folder == "" {
		folder = repository.LockFolder()
	}
	return filepath.Join(folder, cfg.Stanza+".lock")
}
