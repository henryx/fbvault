package job

import (
	"cmp"
	"context"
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
// takes no lock and doesn't use the server.
func List(cfg *config.Config, database string) ([]repo.Backup, error) {
	repository := repo.New(cfg.RepoPath)
	if err := requireStanza(cfg, repository); err != nil {
		return nil, err
	}
	if database != "" {
		return repository.Backups(cfg.Stanza, database)
	}
	backups, err := repository.AllBackups(cfg.Stanza)
	if err != nil {
		return nil, err
	}
	// Those of a database are already by start time.
	slices.SortStableFunc(backups, func(a, b repo.Backup) int { return cmp.Compare(a.Database, b.Database) })
	return backups, nil
}

// History returns the runs of nbackup that Firebird recorded in a database, an
// alias or a path on the server, whoever made them. It takes no lock.
func History(ctx context.Context, cfg *config.Config, server HistoryServer, database string) ([]HistoryEntry, error) {
	backups, err := List(cfg, database)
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
