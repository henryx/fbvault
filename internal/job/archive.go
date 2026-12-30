package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

// archive makes the backup b by copying the file of the database, locked, to
// the repository.
func archive(ctx context.Context, t *tracker, cfg *config.Config, repository *repo.Repo, fb Source, b repo.Backup) (_ repo.Backup, err error) {
	database, err := fb.Database(ctx, b.Database)
	if err != nil {
		return b, err
	}
	if database.Locked {
		return b, fmt.Errorf("the database %s is already locked, not by FBVault: wait for the end of the other backup, or unlock it with ALTER DATABASE END BACKUP", b.Database)
	}
	// Before the lock: if FBVault can't read the file, there is no need for it.
	file, err := fb.OpenDatabase(ctx, database)
	if err != nil {
		return b, err
	}
	stored := false
	defer func() {
		closeErr := file.Close()
		if closeErr != nil && stored {
			closeErr = storedError(b, closeErr)
		}
		err = errors.Join(err, closeErr)
	}()

	if err := t.step("locking the database"); err != nil {
		return b, err
	}
	// The last moment: the lock doesn't stop for a cancellation.
	if err := ctx.Err(); err != nil {
		return b, fmt.Errorf("lock the database %s: %w", b.Database, err)
	}
	if err := repository.MarkLocked(cfg.Stanza, b.Database, ""); err != nil {
		return b, err
	}
	// A cancelled request may lock the database all the same.
	err = fb.LockDatabase(context.WithoutCancel(ctx), b.Database)
	if firebird.Refused(err) {
		return b, errors.Join(err, repository.UnmarkLocked(cfg.Stanza, b.Database))
	}
	if err != nil {
		return b, fmt.Errorf("the database %s may be locked: the next backup unlocks it, or run ALTER DATABASE END BACKUP: %w", b.Database, err)
	}
	defer func() {
		// Also if the job is cancelled.
		unlockErr := fb.UnlockDatabase(context.WithoutCancel(ctx), b.Database)
		if unlockErr == nil {
			unlockErr = repository.UnmarkLocked(cfg.Stanza, b.Database)
		} else {
			unlockErr = fmt.Errorf("the database %s may still be locked: the next backup unlocks it, or run ALTER DATABASE END BACKUP: %w", b.Database, unlockErr)
		}
		if unlockErr != nil && stored {
			unlockErr = storedError(b, unlockErr)
		}
		err = errors.Join(err, unlockErr)
	}()

	header, err := file.Header()
	if err != nil {
		// Also if the file is not a database.
		return b, fmt.Errorf("read the header of %s: %w: if it is not the file that the server locked (%s), check data-path and data-local-path", file.Name(), err, database.Path)
	}
	if !header.Locked {
		return b, fmt.Errorf("%s is not the file that the server locked (%s): check data-path and data-local-path", file.Name(), database.Path)
	}
	if header.MoreFiles {
		return b, moreFilesError(b.Database)
	}
	if err := repository.MarkLocked(cfg.Stanza, b.Database, header.GUID); err != nil {
		return b, err
	}
	if err := t.step("copying the database to the repository"); err != nil {
		return b, err
	}
	b.GUID = header.GUID
	b.ID = repo.NewID(b.Mode, b.Type, b.Start, "")
	added, err := repository.Add(ctx, cfg.Stanza, b, cfg.CompressType, file)
	if err != nil {
		return b, err
	}
	stored = true
	return added, nil
}

// unlockLeft unlocks a database that an archive backup left locked because it
// was killed.
func unlockLeft(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, fb Unlocker, name string) error {
	guid, marked, err := repository.Locked(cfg.Stanza, name)
	if err != nil || !marked {
		return err
	}
	database, err := fb.Database(ctx, name)
	if err != nil {
		return err
	}
	ours := database.Locked
	if ours && guid != "" {
		// Someone may have unlocked it, and someone else locked it again.
		if ours, err = hasGUID(ctx, fb, database, guid); err != nil {
			return fmt.Errorf("the database %s is locked, and FBVault can't tell whether by an archive backup that was killed: if so, run ALTER DATABASE END BACKUP: %w", name, err)
		}
	}
	if ours {
		logger.Warn("unlocking the database, which a killed backup left locked", "database", name)
		if err := fb.UnlockDatabase(ctx, name); err != nil {
			return err
		}
	}
	return repository.UnmarkLocked(cfg.Stanza, name)
}

// hasGUID tells whether the file of a database has the GUID of a lock.
func hasGUID(ctx context.Context, fb Unlocker, database firebird.Database, guid string) (_ bool, err error) {
	file, err := fb.OpenDatabase(ctx, database)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	header, err := file.Header()
	if err != nil {
		return false, err
	}
	return header.GUID == guid, nil
}
