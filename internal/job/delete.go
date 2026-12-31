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
// it, it deletes them too with cascade, and fails without. While the database
// has damaged backups it deletes only those, since they may need the others.
func Delete(ctx context.Context, logger *slog.Logger, cfg *config.Config, database, id string, cascade bool) (err error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	ctx, release, err := lockStanza(ctx, logger, cfg, repository, "delete")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()

	backups, err := readBackups(ctx, cfg, database)
	damaged := repo.DamagedIn(err)
	if err != nil && damaged == nil {
		return err
	}
	target := repo.Backup{ID: id, Database: database}
	i := slices.IndexFunc(backups, func(b repo.Backup) bool { return b.ID == id })
	switch {
	case slices.ContainsFunc(damaged, func(d repo.Damaged) bool { return d.ID == id }):
	case i < 0:
		return fmt.Errorf("the backup %s of %s is not in the repository", id, database)
	case damaged != nil:
		return fmt.Errorf("can't tell whether another backup needs %s: %w: delete the damaged one first", id, err)
	default:
		target = backups[i]
	}
	dependents := repo.DependsOn(backups, id)
	if len(dependents) > 0 && !cascade {
		ids := make([]string, 0, len(dependents))
		for _, b := range dependents {
			ids = append(ids, b.ID)
		}
		return fmt.Errorf("other backups need %s: %s: delete them first, or all together with --cascade", id, strings.Join(ids, ", "))
	}
	return deleteBackups(ctx, logger, cfg, repository, append([]repo.Backup{target}, dependents...))
}

// Expire deletes the backups that the retention setting doesn't keep, of a
// database or of all those of the stanza if database is empty. It deletes none
// of a database that has a damaged one, and fails at the end.
func Expire(ctx context.Context, logger *slog.Logger, cfg *config.Config, database string) (err error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	ctx, release, err := lockStanza(ctx, logger, cfg, repository, "expire")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	return expire(ctx, logger, cfg, repository, database)
}

// expire is Expire for a caller that has the lock of the stanza.
func expire(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, database string) error {
	expired, damagedErr := ListExpired(ctx, cfg, database)
	if damagedErr != nil && repo.DamagedIn(damagedErr) == nil {
		return damagedErr
	}
	if err := deleteBackups(ctx, logger, cfg, repository, expired); err != nil {
		return err
	}
	logger.Info("expire completed", "deleted", len(expired))
	return damagedErr
}

// ListExpired returns the backups that Expire would delete, in the order of
// List. If a database has a damaged backup, which may need the others, it
// returns those of the other databases with a repo.DamagedError. It takes no
// lock.
func ListExpired(ctx context.Context, cfg *config.Config, database string) ([]repo.Backup, error) {
	if cfg.RetentionFull == 0 {
		return nil, fmt.Errorf("%w: repo-retention-full", config.ErrMissing)
	}
	backups, err := readBackups(ctx, cfg, database)
	damaged := repo.DamagedIn(err)
	if err != nil && damaged == nil {
		return nil, err
	}
	if damaged != nil {
		err = fmt.Errorf("nothing expires of a database with a damaged backup: %w: delete it with delete --set", err)
		backups = slices.DeleteFunc(backups, func(b repo.Backup) bool {
			return slices.ContainsFunc(damaged, func(d repo.Damaged) bool { return d.Database == b.Database })
		})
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
	return expired, err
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
		if err := repository.Delete(ctx, cfg.Stanza, b); err != nil {
			return err
		}
		logger.Info("backup deleted", "database", b.Database, "id", b.ID)
		left = slices.Delete(left, next, next+1)
	}
	return nil
}
