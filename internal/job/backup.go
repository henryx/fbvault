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
// backup in the repository. The setting mode says how. backupType is repo.Full,
// or for a physical backup also repo.Diff or repo.Incr; without a full backup,
// these become full. With the setting repo-expire-auto, the old backups of the
// database then expire.
func Backup(ctx context.Context, logger *slog.Logger, cfg *config.Config, server Server, database, backupType string) (err error) {
	if cfg.ExpireAuto && cfg.RetentionFull == 0 {
		return fmt.Errorf("%w: repo-retention-full, which repo-expire-auto needs", config.ErrMissing)
	}
	if cfg.Mode == repo.Archive && cfg.DataPath == "" && cfg.DataLocalPath != "" {
		return fmt.Errorf("%w: data-path, which data-local-path needs", config.ErrMissing)
	}
	repository := repo.New(cfg.RepoPath)
	held, err := lockStanza(logger, cfg, repository, "backup")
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
	// A damaged one must not prevent new ones: the server chooses the base, and
	// store checks that it is one of the others.
	backups, err := repository.Backups(cfg.Stanza, database)
	if err := warnDamaged(logger, err); err != nil {
		return "", err
	}
	var base base
	if cfg.Mode == repo.Physical {
		// Those of the other modes are not in the chains.
		physical := slices.DeleteFunc(slices.Clone(backups), func(b repo.Backup) bool { return b.Mode != repo.Physical })
		if backupType != repo.Full && !slices.ContainsFunc(physical, isFull) {
			logger.Warn("no full backup in the repository: making one instead", "database", database, "type", backupType)
			backupType = repo.Full
		}
		if base, err = newBase(database, backupType, physical); err != nil {
			return "", err
		}
	}
	if err := t.step("connecting to the server"); err != nil {
		return "", err
	}
	version, err := server.Version(ctx)
	if err != nil {
		return "", err
	}
	if err := newSpool(cfg).clean(logger); err != nil {
		return "", err
	}
	if err := unlockLeft(ctx, t.logger, cfg, repository, server, database); err != nil {
		return "", err
	}
	start, err := startTime(ctx, backups)
	if err != nil {
		return "", err
	}
	b := repo.Backup{Mode: cfg.Mode, Type: backupType, Database: database, Server: version, Start: start}

	logger.Info("backup started", "database", database, "mode", b.Mode, "type", b.Type)
	if b.Mode == repo.Archive {
		b, err = archive(ctx, t, cfg, repository, server, b)
	} else {
		b, err = backupToSpool(ctx, t, cfg, repository, server, b, base)
	}
	if err != nil {
		return "", err
	}
	logger.Info("backup completed", "database", database, "id", b.ID, "mode", b.Mode, "type", b.Type, "size", b.Size, "stored-size", b.StoredSize)
	t.job.SetBackup(b.ID)
	return b.ID, t.step(b.ID)
}

// backupToSpool makes the backup b, physical or logical: the server writes it to
// the spool folder.
func backupToSpool(ctx context.Context, t *tracker, cfg *config.Config, repository *repo.Repo, server Server, b repo.Backup, base base) (_ repo.Backup, err error) {
	shared := newSpool(cfg)
	name := shared.newName(spoolExtension(b))
	defer func() { err = errors.Join(err, shared.remove(name)) }()
	if err := t.step("the server is making the backup"); err != nil {
		return b, err
	}
	if b.Mode == repo.Logical {
		err = server.Export(ctx, b.Database, shared.serverPath(name))
	} else {
		err = server.Backup(ctx, b.Database, shared.serverPath(name), base.level)
	}
	if errors.Is(err, firebird.ErrNoBase) {
		return b, fmt.Errorf("%w: %w", base.err, err)
	}
	if err != nil {
		return b, err
	}
	if err := t.step("storing the backup in the repository"); err != nil {
		return b, err
	}
	return store(ctx, cfg, repository, b, base, shared, name)
}

// spoolExtension returns the extension of a backup in the spool folder. The
// server restores an archive backup with nbackup, as a physical one.
func spoolExtension(b repo.Backup) string {
	if b.Mode == repo.Logical {
		return ".fbk"
	}
	return ".nbk"
}

// base tells what a new backup is based on.
type base struct {
	level   int           // of nbackup, for the new backup
	backups []repo.Backup // the server must base it on one of these; none for a full one
	full    string        // the ID of the full backup of an incremental one
	err     error         // if the server can't, or bases it on another one
}

// newBase returns the base of a new backup. backups are those the repository
// has, all physical. The server chooses it, from the history of the database: the last backup
// of the level below.
func newBase(database, backupType string, backups []repo.Backup) (base, error) {
	switch backupType {
	case repo.Diff:
		return base{
			level:   1,
			backups: slices.DeleteFunc(slices.Clone(backups), func(b repo.Backup) bool { return !isFull(b) }),
			err: fmt.Errorf("the history of %s doesn't continue from a full backup in the repository, so a differential one can't be restored: make a new one with --type full",
				database),
		}, nil
	case repo.Incr:
		newest := backups[len(backups)-1]
		chain, err := repo.ChainOf(backups, newest)
		if err != nil {
			return base{}, fmt.Errorf("an incremental backup can't be restored: %w: make a new one with --type diff", err)
		}
		// A differential backup has the same base as an incremental one that
		// follows a full one, so it would fail too.
		advice := repo.Diff
		if isFull(newest) {
			advice = repo.Full
		}
		return base{
			level:   len(chain),
			backups: []repo.Backup{newest},
			full:    chain[0].ID,
			err: fmt.Errorf("the history of %s doesn't continue from %s, the last backup in the repository, so an incremental one can't be restored: make a new one with --type %s",
				database, newest.ID, advice),
		}, nil
	default:
		return base{}, nil
	}
}

// errMoreFiles is the error of a backup that would be, or is, incomplete.
var errMoreFiles = errors.New("more than one file, and only the first one would be copied")

func moreFilesError(database string) error {
	return fmt.Errorf("the database %s has %w: back it up with --mode logical", database, errMoreFiles)
}

// store stores the file name of the spool folder, which the server made for the
// backup b.
func store(ctx context.Context, cfg *config.Config, repository *repo.Repo, b repo.Backup, base base, shared spool, name string) (_ repo.Backup, err error) {
	file, err := os.Open(shared.localPath(name)) //nolint:gosec // in the spool folder
	if err != nil {
		return b, shared.readError("the backup", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if b.Mode == repo.Logical {
		b.ID = repo.NewID(b.Mode, b.Type, b.Start, "")
		return repository.Add(ctx, cfg.Stanza, b, cfg.CompressType, file)
	}
	header, err := firebird.ReadBackupHeader(file)
	if err != nil {
		return b, fmt.Errorf("the backup that the server made: %w", err)
	}
	if header.MoreFiles {
		return b, moreFilesError(b.Database)
	}

	b.GUID = header.GUID
	full := base.full
	if b.Type != repo.Full {
		i := slices.IndexFunc(base.backups, func(b repo.Backup) bool { return b.GUID == header.BasedOn })
		if header.BasedOn == "" || i < 0 {
			return b, base.err
		}
		b.BasedOn = base.backups[i].ID
		if b.Type == repo.Diff {
			full = b.BasedOn
		}
	}
	b.ID = repo.NewID(b.Mode, b.Type, b.Start, full)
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
