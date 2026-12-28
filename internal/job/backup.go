package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

// Backup backs up a database, an alias or a path on the server, and stores the
// backup in the repository. backupType is repo.Full or repo.Diff; without a
// full backup, a differential one becomes full. With the setting
// repo-expire-auto, the old backups of the database then expire.
func Backup(ctx context.Context, logger *slog.Logger, cfg *config.Config, server Server, database, backupType string) (err error) {
	if cfg.ExpireAuto && cfg.RetentionFull == 0 {
		return fmt.Errorf("%w: repo-retention-full, which repo-expire-auto needs", config.ErrMissing)
	}
	repository := repo.New(cfg.RepoPath)
	held, err := lockStanza(cfg, repository)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()

	if err := requireStanza(cfg, repository); err != nil {
		return err
	}
	var id string
	err = track(ctx, logger, cfg, repository, "backup", database, func(ctx context.Context, t *tracker) error {
		id, err = backup(ctx, t, cfg, repository, server, database, backupType)
		return err
	})
	if err != nil || !cfg.ExpireAuto {
		return err
	}
	// The job has ended, so status shows the backup as completed whatever
	// happens here; the stanza is still locked.
	if err := expire(ctx, logger, cfg, repository, database); err != nil {
		return fmt.Errorf("the backup %s is stored, but the old ones did not expire: %w", id, err)
	}
	return nil
}

// backup makes a backup and returns its ID.
func backup(ctx context.Context, t *tracker, cfg *config.Config, repository *repo.Repo, server Server, database, backupType string) (id string, err error) {
	logger := t.logger
	backups, err := repository.Backups(cfg.Stanza, database)
	if err != nil {
		return "", err
	}
	if backupType == repo.Diff && !slices.ContainsFunc(backups, isFull) {
		logger.Warn("no full backup in the repository: making one instead of a differential one", "database", database)
		backupType = repo.Full
	}
	if err := t.step("connecting to the server"); err != nil {
		return "", err
	}
	version, err := server.Version(ctx)
	if err != nil {
		return "", err
	}
	shared := newSpool(cfg)
	if err := shared.clean(logger); err != nil {
		return "", err
	}
	start, err := startTime(ctx, backups)
	if err != nil {
		return "", err
	}
	b := repo.Backup{Type: backupType, Database: database, Server: version, Start: start}

	logger.Info("backup started", "database", database, "type", backupType)
	name := shared.newName(".nbk")
	defer func() { err = errors.Join(err, shared.remove(name)) }()
	level := 0
	if backupType == repo.Diff {
		level = 1
	}
	if err := t.step("the server is making the backup"); err != nil {
		return "", err
	}
	err = server.Backup(ctx, database, shared.serverPath(name), level)
	if errors.Is(err, firebird.ErrNoBase) {
		return "", fmt.Errorf("the history of %s has no full backup to base a differential one on, as after a restore: make a new one with --type full: %w", database, err)
	}
	if err != nil {
		return "", err
	}
	if err := t.step("storing the backup in the repository"); err != nil {
		return "", err
	}
	b, err = store(ctx, cfg, repository, b, backups, shared, name)
	if err != nil {
		return "", err
	}
	logger.Info("backup completed", "database", database, "id", b.ID, "type", b.Type, "size", b.Size, "stored-size", b.StoredSize)
	t.job.SetBackup(b.ID)
	return b.ID, t.step(b.ID)
}

// errMoreFiles is the error of a backup that would be, or is, incomplete.
var errMoreFiles = errors.New("more than one file, and nbackup copies only the first one")

// store stores the file name of the spool folder, which the server made for the
// backup b. backups are those the repository has.
func store(ctx context.Context, cfg *config.Config, repository *repo.Repo, b repo.Backup, backups []repo.Backup, shared spool, name string) (_ repo.Backup, err error) {
	file, err := os.Open(shared.localPath(name)) //nolint:gosec // in the spool folder
	if err != nil {
		return b, shared.readError("the backup", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	header, err := firebird.ReadBackupHeader(file)
	if err != nil {
		return b, fmt.Errorf("the backup that the server made: %w", err)
	}
	if header.MoreFiles {
		return b, fmt.Errorf("the database %s has %w: back it up with gbak instead", b.Database, errMoreFiles)
	}

	b.GUID = header.GUID
	if b.Type == repo.Diff {
		i := slices.IndexFunc(backups, func(full repo.Backup) bool { return isFull(full) && full.GUID == header.BasedOn })
		if header.BasedOn == "" || i < 0 {
			return b, fmt.Errorf("the last full backup of %s is not in the repository, so a differential one can't be restored: make a new one with --type full", b.Database)
		}
		b.BasedOn = backups[i].ID
	}
	b.ID = repo.NewID(b.Start, b.BasedOn)
	return repository.Add(ctx, cfg.Stanza, b, cfg.CompressType, file)
}

func isFull(b repo.Backup) bool { return b.Type == repo.Full }

func requireStanza(cfg *config.Config, repository *repo.Repo) error {
	exists, err := repository.StanzaExists(cfg.Stanza)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("the stanza %s is not in the repository %s: run stanza-create", cfg.Stanza, cfg.RepoPath)
	}
	return nil
}

// startTime returns the current time, to the second. The IDs of the backups
// have it, so if one started in this second it waits for the next.
func startTime(ctx context.Context, backups []repo.Backup) (time.Time, error) {
	for {
		now := time.Now().UTC()
		start := now.Truncate(time.Second)
		if !slices.ContainsFunc(backups, func(b repo.Backup) bool { return b.Start.Equal(start) }) {
			return start, nil
		}
		select {
		case <-ctx.Done():
			return time.Time{}, fmt.Errorf("start the backup: %w", ctx.Err())
		case <-time.After(start.Add(time.Second).Sub(now)):
		}
	}
}

// clean deletes the files that a command of the stanza left in the spool folder
// because it was killed. The caller must have the lock of the stanza.
func (s spool) clean(logger *slog.Logger) error {
	entries, err := os.ReadDir(s.local)
	if err != nil {
		return fmt.Errorf("read the spool folder (spool-local-path): %w", err)
	}
	for _, entry := range entries {
		token, ok := strings.CutPrefix(entry.Name(), s.prefix)
		// The name of another stanza may start with that of this one.
		if !ok || strings.Contains(token, "-") {
			continue
		}
		logger.Warn("deleting a file left in the spool folder", "file", entry.Name())
		if err := s.remove(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}
