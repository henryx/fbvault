package job

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

// archive makes the backup b by copying the file of the database, locked, to
// the repository.
func archive(ctx context.Context, t *tracker, cfg *config.Config, repository *repo.Repo, server Server, b repo.Backup) (_ repo.Backup, err error) {
	database, err := server.Database(ctx, b.Database)
	if err != nil {
		return b, err
	}
	if database.Locked {
		return b, fmt.Errorf("the database %s is already locked, not by FBVault: wait for the end of the other backup, or unlock it with ALTER DATABASE END BACKUP", b.Database)
	}
	// Before the lock: if FBVault can't read the file, there is no need for it.
	file, err := openData(cfg, database.Path)
	if err != nil {
		return b, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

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
	err = defaultPatience().insist(context.WithoutCancel(ctx), t.logger, server, "the lock of the database", func(ctx context.Context) error {
		return server.LockDatabase(ctx, b.Database)
	})
	if firebird.Refused(err) {
		return b, errors.Join(err, repository.UnmarkLocked(cfg.Stanza, b.Database))
	}
	if err != nil {
		return b, fmt.Errorf("the database %s may be locked: the next backup unlocks it, or run ALTER DATABASE END BACKUP: %w", b.Database, err)
	}
	stored := false
	defer func() {
		// Also if the job is cancelled.
		unlockErr := unlock(context.WithoutCancel(ctx), t.logger, server, b.Database)
		if unlockErr == nil {
			err = errors.Join(err, repository.UnmarkLocked(cfg.Stanza, b.Database))
			return
		}
		unlockErr = fmt.Errorf("the database %s may still be locked: the next backup unlocks it, or run ALTER DATABASE END BACKUP: %w", b.Database, unlockErr)
		if stored {
			unlockErr = fmt.Errorf("the backup %s is stored, but %w", b.ID, unlockErr)
		}
		err = errors.Join(err, unlockErr)
	}()

	header, err := firebird.ReadBackupHeader(file)
	if err != nil || !header.Locked {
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

// unlock unlocks a database. It fails if the server stops answering.
func unlock(ctx context.Context, logger *slog.Logger, server Server, database string) error {
	return defaultPatience().insist(ctx, logger, server, "the unlock of the database", func(ctx context.Context) error {
		return server.UnlockDatabase(ctx, database)
	})
}

// unlockLeft unlocks a database that an archive backup left locked because it
// was killed.
func unlockLeft(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo, server Server, name string) error {
	guid, marked, err := repository.Locked(cfg.Stanza, name)
	if err != nil || !marked {
		return err
	}
	database, err := server.Database(ctx, name)
	if err != nil {
		return err
	}
	ours := database.Locked
	if ours && guid != "" {
		// Someone may have unlocked it, and someone else locked it again.
		if ours, err = hasGUID(cfg, database.Path, guid); err != nil {
			return fmt.Errorf("the database %s is locked, and FBVault can't tell whether by an archive backup that was killed: if so, run ALTER DATABASE END BACKUP: %w", name, err)
		}
	}
	if ours {
		logger.Warn("unlocking the database, which a killed backup left locked", "database", name)
		if err := unlock(ctx, logger, server, name); err != nil {
			return err
		}
	}
	return repository.UnmarkLocked(cfg.Stanza, name)
}

func hasGUID(cfg *config.Config, serverPath, guid string) (_ bool, err error) {
	file, err := openData(cfg, serverPath)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	header, err := firebird.ReadBackupHeader(file)
	if err != nil {
		return false, err
	}
	return header.GUID == guid, nil
}

// openData opens the file of a database, given its path on the server.
func openData(cfg *config.Config, serverPath string) (*os.File, error) {
	path, err := localDataPath(cfg, serverPath)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path) //nolint:gosec // the file of the database
	if err == nil {
		return file, nil
	}
	err = fmt.Errorf("read the file of the database (data-local-path): %w", err)
	switch {
	case errors.Is(err, fs.ErrPermission):
		uid := os.Getuid()
		return nil, fmt.Errorf("%w: give the user that runs fbvault access to the folder: setfacl -R -m u:%d:rX -m d:u:%d:rX '%s'",
			err, uid, uid, filepath.Dir(path))
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w: the server has it at %s: set data-path and data-local-path if FBVault sees that folder at another path", err, serverPath)
	default:
		return nil, err
	}
}

// localDataPath returns the path, as FBVault sees it, of a file of the server,
// which may run on Windows.
func localDataPath(cfg *config.Config, serverPath string) (string, error) {
	if cfg.DataPath == "" {
		return serverPath, nil
	}
	rest, ok := strings.CutPrefix(serverPath, strings.TrimRight(cfg.DataPath, `/\`))
	if !ok || rest == "" || !strings.ContainsRune(`/\`, rune(rest[0])) {
		return "", fmt.Errorf("the file of the database, %s, is not in data-path (%s)", serverPath, cfg.DataPath)
	}
	if rest[0] == '\\' {
		rest = strings.ReplaceAll(rest, `\`, "/")
	}
	return filepath.Join(cfg.DataLocalPath, rest), nil
}
