package job

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

// HistoryServer is what History needs of a Firebird server.
type HistoryServer interface {
	History(ctx context.Context, database string) ([]firebird.HistoryEntry, error)
}

// HistoryEntry is a run of nbackup, with the ID of its backup if the repository
// has it.
type HistoryEntry struct {
	firebird.HistoryEntry
	Backup *string `json:"backup"`
}

// List returns the backups of a database in the repository, or those of all the
// databases of the stanza if database is empty, by database and start time. It
// takes no lock and doesn't use the server. It logs a warning for each damaged
// one.
func List(ctx context.Context, logger *slog.Logger, cfg *config.Config, database string) ([]repo.Backup, error) {
	backups, err := readBackups(ctx, cfg, database)
	return backups, warnDamaged(logger, err)
}

// warnDamaged logs a warning for each damaged file that an error tells about,
// and returns the error if it is another one.
func warnDamaged(logger *slog.Logger, err error) error {
	damaged := repo.DamagedIn(err)
	if damaged == nil {
		return err
	}
	for _, d := range damaged {
		logger.Warn("ignoring a damaged file in the repository", "file", d.Path, "error", d.Err)
	}
	return nil
}

// readBackups is List, but if some backups are damaged it returns the others
// with a repo.DamagedError.
func readBackups(ctx context.Context, cfg *config.Config, database string) ([]repo.Backup, error) {
	repository, err := openRepository(cfg)
	if err != nil {
		return nil, err
	}
	if err := requireStanza(ctx, cfg, repository); err != nil {
		return nil, err
	}
	if database != "" {
		return repository.Backups(ctx, cfg.Stanza, database)
	}
	backups, err := repository.AllBackups(ctx, cfg.Stanza)
	if err != nil && repo.DamagedIn(err) == nil {
		return nil, err
	}
	// Those of a database are already by start time.
	slices.SortStableFunc(backups, func(a, b repo.Backup) int { return cmp.Compare(a.Database, b.Database) })
	return backups, err
}

// History returns the runs of nbackup that Firebird recorded in a database, an
// alias or a path on the server, whoever made them. It takes no lock.
func History(ctx context.Context, logger *slog.Logger, cfg *config.Config, server HistoryServer, database string) ([]HistoryEntry, error) {
	backups, err := List(ctx, logger, cfg, database)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string, len(backups))
	for _, b := range backups {
		// Firebird records only these.
		if b.Mode == repo.Physical {
			ids[b.GUID] = b.ID
		}
	}
	recorded, err := server.History(ctx, database)
	if err != nil {
		return nil, err
	}
	history := make([]HistoryEntry, 0, len(recorded))
	for _, h := range recorded {
		entry := HistoryEntry{HistoryEntry: h}
		if id, ok := ids[h.GUID]; ok {
			entry.Backup = &id
		}
		history = append(history, entry)
	}
	return history, nil
}
