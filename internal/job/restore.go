package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"fbvault/internal/config"
	"fbvault/internal/repo"
)

// Restore restores the backup of a database with an ID, or the latest one if id
// is empty, to target: an alias or a path on the server, or the database itself
// if it is empty. The server fails if target exists.
func Restore(ctx context.Context, logger *slog.Logger, cfg *config.Config, fb Firebird, database, id, target string) (err error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	ctx, release, err := lockStanza(ctx, logger, cfg, repository, "restore")
	if err != nil {
		return err
	}
	defer func() { err = release(err) }()

	if err := requireStanza(ctx, cfg, repository); err != nil {
		return err
	}
	return track(ctx, logger, cfg, repository, "restore", database, func(ctx context.Context, t *tracker) error {
		return restore(ctx, t, cfg, repository, fb, database, id, target)
	})
}

func restore(ctx context.Context, t *tracker, cfg *config.Config, repository *repo.Repo, fb Firebird, database, id, target string) (err error) {
	logger := t.logger
	chain, err := repository.Chain(ctx, cfg.Stanza, database, id)
	if err != nil {
		return err
	}
	last := chain[len(chain)-1]
	t.job.SetBackup(last.ID)
	if err := t.step(ctx, "connecting to the server"); err != nil {
		return err
	}
	// Copying a large backup is for nothing if the server can't be reached.
	if _, err := fb.Version(ctx); err != nil {
		return err
	}
	if err := fb.Clean(ctx); err != nil {
		return err
	}
	if target == "" {
		target = database
	}
	logger.Info("restore started", "database", database, "id", last.ID, "target", target)

	if err := checkRoom(ctx, fb, chain); err != nil {
		return err
	}
	if err := t.step(ctx, "copying the backup to the spool folder"); err != nil {
		return err
	}
	names := make([]string, 0, len(chain))
	for _, b := range chain {
		name, receiveErr := fb.Receive(ctx, b.Mode == repo.Logical, func(w io.Writer) error {
			return repository.Read(ctx, cfg.Stanza, b, w)
		})
		if receiveErr != nil {
			return receiveErr
		}
		// Also if the job is cancelled.
		defer func() { err = errors.Join(err, fb.Discard(context.WithoutCancel(ctx), name)) }()
		names = append(names, name)
		if b.Mode == repo.Logical {
			continue
		}
		if err := checkComplete(ctx, fb, name); err != nil {
			return fmt.Errorf("the backup %s can't be restored: %w", b.ID, err)
		}
	}
	if err := t.step(ctx, "the server is restoring the backup"); err != nil {
		return err
	}
	if last.Mode == repo.Logical {
		err = fb.Import(ctx, target, names[0])
	} else {
		err = fb.Restore(ctx, target, names...)
	}
	if err != nil {
		return err
	}
	logger.Info("restore completed", "database", database, "id", last.ID, "target", target)
	t.result = last.ID
	return nil
}

// checkRoom checks that the spool folder has room for a chain of backups, which
// are there uncompressed and all together. Copying them for nothing can take
// long.
func checkRoom(ctx context.Context, spool Room, chain []repo.Backup) error {
	free, known, err := spool.FreeSpace(ctx)
	if err != nil {
		return err
	}
	var needed int64
	for _, b := range chain {
		needed += b.Size
	}
	if known && free < needed {
		return fmt.Errorf("the restore needs %s in the spool folder (spool-local-path), for the backup and those it is based on, uncompressed, and only %s are free",
			repo.FormatSize(needed), repo.FormatSize(free))
	}
	return nil
}

// ListFiles prints the files that Restore would read, one for each line and in
// order. It takes no lock and doesn't use the server.
func ListFiles(ctx context.Context, cfg *config.Config, stdout io.Writer, database, id string) error {
	repository, err := openRepository(cfg)
	if err != nil {
		return err
	}
	if err := requireStanza(ctx, cfg, repository); err != nil {
		return err
	}
	chain, err := repository.Chain(ctx, cfg.Stanza, database, id)
	if err != nil {
		return err
	}
	for _, b := range chain {
		if _, err := fmt.Fprintln(stdout, repository.DataPath(cfg.Stanza, b)); err != nil {
			return fmt.Errorf("print the files: %w", err)
		}
	}
	return nil
}

// checkComplete checks that a backup is of a database with only one file.
// FBVault 0.1.0 stored the others too. A database restored from one is not only
// incomplete: it uses the other files of the original.
func checkComplete(ctx context.Context, fb Firebird, name string) error {
	header, err := fb.Header(ctx, name)
	if err != nil {
		return err
	}
	if header.MoreFiles {
		return fmt.Errorf("its database had %w", errMoreFiles)
	}
	return nil
}
