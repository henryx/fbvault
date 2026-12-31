package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"fbvault/internal/config"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
	"fbvault/internal/s3"
)

// openRepository returns the repository of the settings. It doesn't connect.
func openRepository(cfg *config.Config) (*repo.Repo, error) {
	if cfg.S3 == nil {
		return repo.New(cfg.RepoPath), nil
	}
	client, err := s3.New(s3.Config{
		Endpoint: cfg.S3.Endpoint, Region: cfg.S3.Region, Bucket: cfg.S3.Bucket, Style: cfg.S3.URIStyle,
		Key: string(cfg.S3.Key), Secret: string(cfg.S3.KeySecret), CAFile: cfg.S3.CAFile, VerifyTLS: cfg.S3.VerifyTLS,
	})
	if err != nil {
		return nil, fmt.Errorf("open the repository: %w", err)
	}
	return repo.NewS3(client, cfg.RepoPath), nil
}

// repositoryName returns the name of the repository for the user.
func repositoryName(cfg *config.Config) string {
	if cfg.S3 == nil {
		return cfg.RepoPath
	}
	return "s3://" + cfg.S3.Bucket + "/" + strings.Trim(cfg.RepoPath, "/")
}

// inBucket tells whether the lock of the stanza is in the bucket of the
// repository, rather than a file.
func inBucket(cfg *config.Config) bool { return cfg.S3 != nil && cfg.LockPath == "" }

// lockStanza locks a stanza for a command. If another one has the lock, the
// error is lock.ErrLocked and says which. The context that it returns is done
// also if the command loses the lock. The caller must call the function at the
// end, and join its error.
func lockStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (context.Context, func() error, error) {
	held, err := acquireStanza(ctx, logger, cfg, repository, command)
	if err != nil {
		return nil, nil, err
	}
	guarded, cancel := held.Guard(ctx)
	return guarded, func() error {
		cancel()
		return held.Release(ctx)
	}, nil
}

func acquireStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (repo.Lock, error) {
	host, hostErr := os.Hostname()
	owner := lock.Owner{Command: command, Host: host, PID: os.Getpid()}
	var held repo.Lock
	var file *lock.Lock
	var err error
	if inBucket(cfg) {
		held, err = repository.AcquireLock(ctx, cfg.Stanza, owner)
	} else {
		file, err = lock.Acquire(lockPath(cfg, repository))
		held = repo.FileLock{Lock: file}
	}
	if errors.Is(err, lock.ErrLocked) {
		owner, ownerErr := lockOwner(ctx, cfg, repository)
		if ownerErr == nil && owner.PID != 0 {
			err = fmt.Errorf("%w: %s on the host %s, PID %d", err, owner.Command, owner.Host, owner.PID)
		}
		err = errors.Join(err, ownerErr)
	}
	if err != nil {
		return nil, fmt.Errorf("stanza %s: %w", cfg.Stanza, err)
	}
	if file != nil {
		if hostErr == nil {
			hostErr = file.SetOwner(owner)
		}
		if hostErr != nil {
			// Only stanza-unlock needs it, and delete must work on a full disk.
			logger.Warn("can't record which command locks the stanza", "error", hostErr)
		}
	}
	return held, nil
}

// lockOwner returns the command that has the lock of the stanza.
func lockOwner(ctx context.Context, cfg *config.Config, repository *repo.Repo) (lock.Owner, error) {
	if inBucket(cfg) {
		return repository.LockOwner(ctx, cfg.Stanza)
	}
	return lock.OwnerOf(lockPath(cfg, repository))
}

// lockPath returns the path of the lock of the stanza, which is a file.
func lockPath(cfg *config.Config, repository *repo.Repo) string {
	folder := cfg.LockPath
	if folder == "" {
		folder = repository.LockFolder()
	}
	return filepath.Join(folder, cfg.Stanza+".lock")
}
