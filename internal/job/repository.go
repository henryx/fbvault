package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"fbvault/internal/config"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
	"fbvault/internal/s3"
	"fbvault/internal/sftp"
)

// openRepository returns the repository of the settings. It doesn't connect.
func openRepository(cfg *config.Config) (_ *repo.Repo, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("open the repository: %w", err)
		}
	}()
	switch {
	case cfg.S3 != nil:
		client, err := s3.New(s3.Config{
			Endpoint: cfg.S3.Endpoint, Region: cfg.S3.Region, Bucket: cfg.S3.Bucket, Style: cfg.S3.URIStyle,
			Key: string(cfg.S3.Key), Secret: string(cfg.S3.KeySecret), CAFile: cfg.S3.CAFile, VerifyTLS: cfg.S3.VerifyTLS,
		})
		if err != nil {
			return nil, err
		}
		return repo.NewS3(client, cfg.RepoPath), nil
	case cfg.SFTP != nil:
		server := sftp.Config{
			Host: cfg.SFTP.Host, Port: cfg.SFTP.Port, User: cfg.SFTP.User, PrivateKeyFile: cfg.SFTP.PrivateKeyFile,
			Passphrase: string(cfg.SFTP.Passphrase), KnownHostsFile: cfg.SFTP.KnownHostsFile,
		}
		files, err := sftp.New(server)
		if err != nil {
			return nil, err
		}
		locks, err := sftp.New(server)
		if err != nil {
			return nil, err
		}
		return repo.NewSFTP(files, locks, sftpServer(cfg.SFTP), cfg.RepoPath), nil
	default:
		return repo.New(cfg.RepoPath), nil
	}
}

func sftpServer(s *config.SFTP) string {
	return "sftp://" + s.User + "@" + net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

// repositoryName returns the name of the repository for the user.
func repositoryName(cfg *config.Config) string {
	switch {
	case cfg.S3 != nil:
		return "s3://" + cfg.S3.Bucket + "/" + strings.Trim(cfg.RepoPath, "/")
	case cfg.SFTP != nil:
		return sftpServer(cfg.SFTP) + cfg.RepoPath
	default:
		return cfg.RepoPath
	}
}

// onServer tells whether the repository is on a server, rather than in a local
// folder.
func onServer(cfg *config.Config) bool { return cfg.S3 != nil || cfg.SFTP != nil }

// lockOnServer tells whether the lock of the stanza is on the server of the
// repository, rather than a file.
func lockOnServer(cfg *config.Config) bool { return onServer(cfg) && cfg.LockPath == "" }

// lockStanza locks a stanza for a command. If another one has the lock, the
// error is lock.ErrLocked and says which. The context that it returns is done
// also if the command loses the lock. The function is that of guard.
func lockStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (context.Context, func(error) error, error) {
	held, err := acquireStanza(ctx, logger, cfg, repository, command)
	if err != nil {
		return nil, nil, err
	}
	guarded, release := guard(ctx, held)
	return guarded, release, nil
}

// guard returns a context for what a command does while it has a lock, and a
// function that releases the lock. The caller must call it at the end, with the
// error of the command, and return the error that it returns. If stanza-unlock
// asked the command to stop, that is an error only if the command failed: it may
// have ended its work before it noticed.
func guard(ctx context.Context, held repo.Lock) (context.Context, func(error) error) {
	guarded, cancel := held.Guard(ctx)
	return guarded, func(err error) error {
		if err != nil && errors.Is(context.Cause(guarded), repo.ErrStopped) {
			err = errors.Join(err, repo.ErrStopped)
		}
		cancel()
		return errors.Join(err, held.Release(ctx))
	}
}

func acquireStanza(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command string) (repo.Lock, error) {
	host, hostErr := os.Hostname()
	owner := lock.Owner{Command: command, Host: host, PID: os.Getpid()}
	var held repo.Lock
	var file *lock.Lock
	var err error
	if lockOnServer(cfg) {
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
	if lockOnServer(cfg) {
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
