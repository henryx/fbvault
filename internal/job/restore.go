package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

// Restore restores the backup of a database with an ID, or the latest one if id
// is empty, to target: an alias or a path on the server, or the database itself
// if it is empty. The server fails if target exists.
func Restore(ctx context.Context, logger *slog.Logger, cfg *config.Config, server Server, database, id, target string) (err error) {
	repository := repo.New(cfg.RepoPath)
	held, err := lockStanza(logger, cfg, repository, "restore")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()

	if err := requireStanza(cfg, repository); err != nil {
		return err
	}
	return track(ctx, logger, cfg, repository, "restore", database, func(ctx context.Context, t *tracker) error {
		return restore(ctx, t, cfg, repository, server, database, id, target)
	})
}

func restore(ctx context.Context, t *tracker, cfg *config.Config, repository *repo.Repo, server Server, database, id, target string) (err error) {
	logger := t.logger
	chain, err := repository.Chain(cfg.Stanza, database, id)
	if err != nil {
		return err
	}
	last := chain[len(chain)-1]
	t.job.SetBackup(last.ID)
	if err := t.step("connecting to the server"); err != nil {
		return err
	}
	// Copying a large backup is for nothing if the server can't be reached.
	if _, err := server.Version(ctx); err != nil {
		return err
	}
	shared := newSpool(cfg)
	if err := shared.clean(logger); err != nil {
		return err
	}
	if target == "" {
		target = database
	}
	logger.Info("restore started", "database", database, "id", last.ID, "target", target)

	if err := t.step("copying the backup to the spool folder"); err != nil {
		return err
	}
	files := make([]string, 0, len(chain))
	for _, b := range chain {
		name := shared.newName(spoolExtension(b))
		defer func() { err = errors.Join(err, shared.remove(name)) }()
		if err := copyToSpool(ctx, cfg, repository, b, shared.localPath(name)); err != nil {
			return err
		}
		files = append(files, shared.serverPath(name))
		if b.Mode == repo.Logical {
			continue
		}
		if err := checkComplete(shared.localPath(name)); err != nil {
			return fmt.Errorf("the backup %s can't be restored: %w", b.ID, err)
		}
	}
	if err := t.step("the server is restoring the backup"); err != nil {
		return err
	}
	if last.Mode == repo.Logical {
		err = server.Import(ctx, target, files[0])
	} else {
		err = server.Restore(ctx, target, files...)
	}
	if err != nil {
		return err
	}
	logger.Info("restore completed", "database", database, "id", last.ID, "target", target)
	return t.step(last.ID)
}

// ListFiles prints the files that Restore would read, one for each line and in
// order. It takes no lock and doesn't use the server.
func ListFiles(cfg *config.Config, stdout io.Writer, database, id string) error {
	repository := repo.New(cfg.RepoPath)
	if err := requireStanza(cfg, repository); err != nil {
		return err
	}
	chain, err := repository.Chain(cfg.Stanza, database, id)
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
func checkComplete(path string) (err error) {
	file, err := os.Open(path) //nolint:gosec // in the spool folder
	if err != nil {
		return fmt.Errorf("read the backup in the spool folder (spool-local-path): %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	header, err := firebird.ReadBackupHeader(file)
	if err != nil {
		return err
	}
	if header.MoreFiles {
		return fmt.Errorf("its database had %w", errMoreFiles)
	}
	return nil
}

func copyToSpool(ctx context.Context, cfg *config.Config, repository *repo.Repo, b repo.Backup, path string) (err error) {
	//nolint:gosec // the server, another user, may read it as a member of the group
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o660)
	if err != nil {
		return fmt.Errorf("write to the spool folder (spool-local-path): %w", err)
	}
	// Its error may be that of a write, on a network share.
	defer func() { err = errors.Join(err, file.Close()) }()
	return repository.Read(ctx, cfg.Stanza, b, file)
}
