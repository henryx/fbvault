package job

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	"fbvault/internal/config"
	"fbvault/internal/repo"
)

// cancelPoll is how often a job looks for a request to cancel it. Cancel looks
// for the end of the job more often, unless the repository is in a bucket.
const cancelPoll = 500 * time.Millisecond

// tracker records in the repository what a job is doing.
type tracker struct {
	job    *repo.RunningJob
	logger *slog.Logger
	result string // the ID of the backup made or restored, when the job has succeeded
}

// step records what the job starts to do.
func (t *tracker) step(ctx context.Context, message string) error {
	t.logger.Debug(message)
	return t.job.Step(ctx, message)
}

// track runs a job and records it in the repository, for status and cancel. It
// cancels the context of do if cancel asks to. The caller must have the lock of
// the stanza. If the job succeeds but its record can't be written, track only
// logs a warning.
func track(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, command, database string, do func(context.Context, *tracker) error) error {
	running, err := repository.StartJob(ctx, cfg.Stanza, command, database)
	if err != nil {
		return err
	}
	jobCtx, cancel := context.WithCancel(ctx)
	watched := make(chan struct{})
	// It ends when jobCtx does, at the latest after do.
	go func() {
		defer close(watched)
		watchCancel(jobCtx, cancel, logger, running)
	}()
	t := &tracker{job: running, logger: logger}
	err = do(jobCtx, t)
	cancelled := err != nil && jobCtx.Err() != nil
	cancel()
	<-watched

	state, message := repo.Completed, ""
	switch {
	case cancelled && errors.Is(context.Cause(ctx), repo.ErrLostLock):
		state, message = repo.Failed, repo.ErrLostLock.Error()
	case cancelled:
		state, message = repo.Cancelled, running.Message()
		err = fmt.Errorf("cancelled (%s): %w", message, err)
	case err != nil:
		state, message = repo.Failed, err.Error()
	default:
		message = t.result
	}
	finishErr := running.Finish(ctx, state, message)
	if finishErr != nil && err == nil {
		// What it did stays done, and expiring the old backups may free the disk.
		logger.Warn("the job succeeded, but its record can't be written: status may show it as interrupted", "command", command, "database", database, "error", finishErr)
		return nil
	}
	return errors.Join(err, finishErr)
}

// cancelRequester tells whether someone asked to cancel a job.
type cancelRequester interface {
	CancelRequested(ctx context.Context) (bool, error)
}

// watchCancel calls cancel when someone asks to cancel a job. It returns then,
// or when ctx is done.
func watchCancel(ctx context.Context, cancel context.CancelFunc, logger *slog.Logger, running cancelRequester) {
	ticker := time.NewTicker(cancelPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		requested, err := running.CancelRequested(ctx)
		if err != nil && ctx.Err() != nil {
			return // the end of the job interrupted the request
		}
		if err != nil {
			// The job is more important: go on, and try again.
			logger.Warn("can't tell whether to cancel the job", "error", err)
		}
		if requested {
			logger.Info("cancelling the job")
			cancel()
			return
		}
	}
}

// Status returns the last backups and restores of a stanza, the newest first.
// It takes no lock and doesn't use the server. It logs a warning for each
// damaged record.
func Status(ctx context.Context, logger *slog.Logger, cfg *config.Config) ([]repo.Job, error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return nil, err
	}
	if err := requireStanza(ctx, cfg, repository); err != nil {
		return nil, err
	}
	jobs, err := repository.Jobs(ctx, cfg.Stanza)
	return jobs, warnDamaged(logger, err)
}

// Cancel asks the running backup or restore of a stanza to stop, and waits
// until it ends. It fails if none is running, or if the job ended in another
// way.
func Cancel(ctx context.Context, logger *slog.Logger, cfg *config.Config) error {
	jobs, err := Status(ctx, logger, cfg)
	if err != nil {
		return err
	}
	// Not always the first: the clock may have been ahead once.
	i := slices.IndexFunc(jobs, func(j repo.Job) bool { return j.State == repo.Running })
	if i < 0 {
		return fmt.Errorf("no backup or restore of the stanza %s is running", cfg.Stanza)
	}
	target := jobs[i]
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	if err := repository.RequestCancel(ctx, cfg.Stanza, target); err != nil {
		return err
	}
	logger.Info("cancelling", "command", target.Command, "database", target.Database, "host", target.Host, "pid", target.PID)
	poll := cancelPoll / 5
	if cfg.S3 != nil {
		poll = bucketPoll
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the end of the job: %w", ctx.Err())
		case <-time.After(poll):
		}
		now, err := repository.Refresh(ctx, cfg.Stanza, target)
		if repo.DamagedIn(err) != nil || errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("can't tell how the job ended: %w", err)
		}
		switch {
		case err != nil:
			return err
		case now.State == repo.Running:
			continue
		case now.State != repo.Cancelled:
			return fmt.Errorf("the %s of %s ended before it was cancelled: %s: %s", now.Command, now.Database, now.State, now.Message)
		}
		logger.Info("cancelled", "command", now.Command, "database", now.Database)
		return nil
	}
}
