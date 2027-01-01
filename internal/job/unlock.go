package job

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"syscall"
	"time"

	"fbvault/internal/config"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
)

const (
	lockPoll = 50 * time.Millisecond
	// bucketPoll is how often to look at something in a bucket: each time is a
	// request or more.
	bucketPoll = time.Second
	// killLimit is how long a killed process may take to end. It is longer only
	// if the system can't end it, for example while it waits for a network share.
	killLimit = 10 * time.Second
)

// Unlock frees a stanza. If a command has its lock, it fails; with force it ends
// that command, which must run on this host, and kills it if it still runs after
// timeout. If the lock is in a bucket, it asks the command to stop instead, on
// any host, and takes the lock after timeout. Then it unlocks the databases that killed archive backups left locked.
func Unlock(ctx context.Context, logger *slog.Logger, cfg *config.Config, fb Unlocker, force bool, timeout time.Duration) (err error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	if err := requireStanza(ctx, cfg, repository); err != nil {
		return err
	}
	held, err := lockForUnlock(ctx, logger, cfg, repository)
	if errors.Is(err, lock.ErrLocked) {
		if !force {
			return fmt.Errorf("%w: to end it, use --force", err)
		}
		if inBucket(cfg) {
			held, err = evictOwner(ctx, logger, cfg, repository, timeout)
		} else {
			held, err = endOwner(ctx, logger, cfg, repository, timeout)
		}
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release(ctx)) }()
	ctx, cancel := held.Guard(ctx)
	defer cancel()

	if err := repository.ForgetRunning(ctx, cfg.Stanza); err != nil {
		return err
	}
	databases, err := repository.LockedDatabases(ctx, cfg.Stanza)
	if err != nil {
		return err
	}
	var failed []error
	for _, database := range databases {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failed, fmt.Errorf("unlock the databases: %w", err))...)
		}
		if err := unlockLeft(ctx, logger, cfg, repository, fb, database); err != nil {
			failed = append(failed, fmt.Errorf("unlock the database %s: %w", database, err))
		}
	}
	return errors.Join(failed...)
}

func lockForUnlock(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo) (repo.Lock, error) {
	return acquireStanza(ctx, logger, cfg, repository, unlockCommand)
}

const unlockCommand = "stanza-unlock"

// evictOwner asks the command that has the lock of the stanza in the bucket to
// stop, on any host, and returns the lock when that releases it, or takes it
// after timeout. The command then finds that it has lost the lock, and stops.
func evictOwner(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, timeout time.Duration) (repo.Lock, error) {
	owner, err := repository.LockOwner(ctx, cfg.Stanza)
	if err != nil {
		return nil, err
	}
	token, err := repository.AskToStop(ctx, cfg.Stanza)
	if err != nil {
		return nil, fmt.Errorf("ask the command to stop: %w", err)
	}
	logger.Info("ending the command", "command", owner.Command, "host", owner.Host, "pid", owner.PID, "timeout", timeout)
	deadline := time.After(timeout)
	for {
		held, err := lockForUnlock(ctx, logger, cfg, repository)
		if !errors.Is(err, lock.ErrLocked) {
			return held, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the end of the command: %w", ctx.Err())
		case <-deadline:
		case <-time.After(bucketPoll):
			continue
		}
		break
	}
	logger.Warn("taking the lock from the command, which stops when it finds out", "command", owner.Command, "host", owner.Host, "pid", owner.PID)
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("find the name of this host: %w", err)
	}
	// Only from that command: another one may have got the lock since.
	return repository.EvictLock(ctx, cfg.Stanza, lock.Owner{Command: unlockCommand, Host: host, PID: os.Getpid()}, token)
}

// endOwner ends the process that has the lock of the stanza, and returns the
// lock.
func endOwner(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, timeout time.Duration) (repo.Lock, error) {
	path := lockPath(cfg, repository)
	owner, err := lock.OwnerOf(path)
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("find the name of this host: %w", err)
	}
	if owner.PID <= 0 {
		return nil, fmt.Errorf("%w, which is unknown: end it yourself", lock.ErrLocked)
	}
	if owner.Host != host {
		return nil, fmt.Errorf("%w: %s, PID %d: run stanza-unlock on its host, %s", lock.ErrLocked, owner.Command, owner.PID, owner.Host)
	}

	// The handle stays that of this process, even if another gets its PID.
	process, err := os.FindProcess(owner.PID)
	if err != nil {
		return nil, fmt.Errorf("find the process %d: %w", owner.PID, err)
	}
	defer func() { _ = process.Release() }() // it never fails
	isOwner, err := lock.HasOpen(owner.PID, path)
	if errors.Is(err, fs.ErrPermission) {
		return nil, fmt.Errorf("%w: run stanza-unlock as the user of that process, or as root", err)
	}
	if err != nil {
		return nil, err
	}
	if !isOwner {
		// It may have ended just now.
		held, err := lockForUnlock(ctx, logger, cfg, repository)
		if errors.Is(err, lock.ErrLocked) {
			err = fmt.Errorf("%w: no such process has the lock here: it may be in a container: stop that, or run stanza-unlock in it", err)
		}
		return held, err
	}

	if timeout > 0 {
		logger.Info("ending the command", "command", owner.Command, "pid", owner.PID, "timeout", timeout)
		if err := signalProcess(process, syscall.SIGTERM); err != nil {
			return nil, err
		}
		held, err := waitForLock(ctx, logger, cfg, repository, owner, timeout)
		if !errors.Is(err, errStillRuns) {
			return held, err
		}
	}
	logger.Warn("killing the command", "command", owner.Command, "pid", owner.PID)
	if err := signalProcess(process, syscall.SIGKILL); err != nil {
		return nil, err
	}
	held, err := waitForLock(ctx, logger, cfg, repository, owner, killLimit)
	if errors.Is(err, errStillRuns) {
		err = fmt.Errorf("%w after it was killed: the system can't end it, for example because a network share doesn't answer", err)
	}
	return held, err
}

func signalProcess(process *os.Process, signal os.Signal) error {
	if err := process.Signal(signal); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("end the process %d: %w", process.Pid, err)
	}
	return nil
}

var errStillRuns = errors.New("the command still has the lock")

// waitForLock returns the lock of the stanza when its owner releases it, or
// errStillRuns after limit. It fails if another command gets the lock first.
func waitForLock(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, owner lock.Owner, limit time.Duration) (repo.Lock, error) {
	deadline := time.After(limit)
	for {
		held, err := lockForUnlock(ctx, logger, cfg, repository)
		if !errors.Is(err, lock.ErrLocked) {
			return held, err
		}
		now, ownerErr := lock.OwnerOf(lockPath(cfg, repository))
		if ownerErr != nil {
			return nil, ownerErr
		}
		if now.PID != 0 && now != owner {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the end of the command: %w", ctx.Err())
		case <-deadline:
			return nil, errStillRuns
		case <-time.After(lockPoll):
		}
	}
}
