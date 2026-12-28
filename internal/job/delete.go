package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"fbvault/internal/config"
	"fbvault/internal/repo"
)

// Delete deletes the backup of a database with an ID. If other backups need
// it, it deletes them too with cascade, and fails without.
func Delete(ctx context.Context, logger *slog.Logger, cfg *config.Config, database, id string, cascade bool) (err error) {
	repository := repo.New(cfg.RepoPath)
	held, err := lockStanza(cfg, repository)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()

	backups, err := List(cfg, database)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(backups, func(b repo.Backup) bool { return b.ID == id })
	if i < 0 {
		return fmt.Errorf("the backup %s of %s is not in the repository", id, database)
	}
	dependents := repo.DependsOn(backups, id)
	if len(dependents) > 0 && !cascade {
		ids := make([]string, 0, len(dependents))
		for _, b := range dependents {
			ids = append(ids, b.ID)
		}
		return fmt.Errorf("other backups need %s: %s: delete them first, or all together with --cascade", id, strings.Join(ids, ", "))
	}
	return deleteBackups(ctx, logger, cfg, repository, append([]repo.Backup{backups[i]}, dependents...))
}

// Expire deletes the backups that the retention setting doesn't keep, of a
// database or of all those of the stanza if database is empty.
func Expire(ctx context.Context, logger *slog.Logger, cfg *config.Config, database string) (err error) {
	repository := repo.New(cfg.RepoPath)
	held, err := lockStanza(cfg, repository)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()
	return expire(ctx, logger, cfg, repository, database)
}

// expire is Expire for a caller that has the lock of the stanza.
func expire(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, database string) error {
	expired, err := ListExpired(cfg, database)
	if err != nil {
		return err
	}
	if err := deleteBackups(ctx, logger, cfg, repository, expired); err != nil {
		return err
	}
	logger.Info("expire completed", "deleted", len(expired))
	return nil
}

// ListExpired returns the backups that Expire would delete, in the order of
// List. It takes no lock.
func ListExpired(cfg *config.Config, database string) ([]repo.Backup, error) {
	if cfg.RetentionFull == 0 {
		return nil, fmt.Errorf("%w: repo-retention-full", config.ErrMissing)
	}
	backups, err := List(cfg, database)
	if err != nil {
		return nil, err
	}
	var expired []repo.Backup
	// The backups of a database are together.
	for start := 0; start < len(backups); {
		end := start
		for end < len(backups) && backups[end].Database == backups[start].Database {
			end++
		}
		expired = append(expired, repo.Expired(backups[start:end], cfg.RetentionFull)...)
		start = end
	}
	return expired, nil
}

// deleteBackups deletes backups, each after those that need it, so an
// interruption never leaves one without its base. Otherwise the last ones go
// first.
func deleteBackups(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, backups []repo.Backup) error {
	left := slices.Clone(backups)
	for len(left) > 0 {
		next := len(left) - 1
		for i, b := range slices.Backward(left) {
			if !slices.ContainsFunc(left, func(other repo.Backup) bool { return other.Database == b.Database && other.BasedOn == b.ID }) {
				next = i
				break
			}
		}
		b := left[next]
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("delete the backups: %w", err)
		}
		if err := repository.Delete(cfg.Stanza, b); err != nil {
			return err
		}
		logger.Info("backup deleted", "database", b.Database, "id", b.ID)
		left = slices.Delete(left, next, next+1)
	}
	return nil
}
