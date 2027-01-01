package job

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"strings"

	"fbvault/internal/config"
	"fbvault/internal/repo"
	"fbvault/internal/storage"
)

// The results of Verify.
const (
	VerifyOK       = "ok"
	VerifyDamaged  = "damaged"
	VerifyUnusable = "unusable" // not damaged, but one that it needs is damaged or missing
	// VerifyUnreadable tells that it, or one that it needs, could not be read, for
	// a reason that tells nothing of the backup: it may be good.
	VerifyUnreadable = "unreadable"
)

// Verification is the result of the check of a backup.
type Verification struct {
	Database string  `json:"database"`
	ID       string  `json:"id"`
	Mode     *string `json:"mode"` // nil, as Type, if the description is damaged
	Type     *string `json:"type"`
	Result   string  `json:"result"`
	Message  string  `json:"message"` // empty if it is VerifyOK

	backup repo.Backup // without a description it has only the ID and the database
	gone   bool        // deleted after the list of the backups was read
}

// Verify reads the backups of a database, or those of all the databases of the
// stanza if database is empty, and checks that they are as they were made. With
// an ID, it checks only that backup of the database and those it needs. The
// results are by database and start time. If the repository stops answering, it
// doesn't try to read the backups that are left. It takes no lock and doesn't
// use the server; it leaves out the backups that are deleted meanwhile.
func Verify(ctx context.Context, logger *slog.Logger, cfg *config.Config, database, id string) ([]Verification, error) {
	backups, err := readBackups(ctx, cfg, database)
	damaged := repo.DamagedIn(err)
	if err != nil && damaged == nil {
		return nil, err
	}
	all := make([]*Verification, 0, len(backups)+len(damaged))
	for _, b := range backups {
		all = append(all, &Verification{Database: b.Database, ID: b.ID, Mode: &b.Mode, Type: &b.Type, backup: b})
	}
	for _, d := range damaged {
		all = append(all, &Verification{Database: d.Database, ID: d.ID, Result: VerifyDamaged,
			Message: "backup.json: " + d.Err.Error(), backup: repo.Backup{ID: d.ID, Database: d.Database}})
	}
	slices.SortStableFunc(all, func(a, b *Verification) int {
		return cmp.Or(cmp.Compare(a.Database, b.Database), cmp.Compare(startInID(a.ID), startInID(b.ID)))
	})
	if id != "" {
		if all, err = neededBy(all, id); err != nil {
			return nil, err
		}
	}

	repository, err := openRepository(cfg)
	if err != nil {
		return nil, err
	}
	answers := true
	for _, v := range all {
		if !answers {
			// Each would take minutes to fail.
			if v.Result == "" {
				v.Result, v.Message = VerifyUnreadable, "not read: the repository doesn't answer any more"
			}
			continue
		}
		if answers, err = v.check(ctx, logger, cfg, repository); err != nil {
			return nil, err
		}
	}
	return withChains(all), nil
}

// startInID returns the part of an ID with the start time of the backup, which
// a damaged description doesn't tell. It sorts by time.
func startInID(id string) string {
	return id[strings.LastIndex(id, "_")+1:]
}

// neededBy returns, of the backups of a database, the one with an ID and those
// it needs, in the same order.
func neededBy(all []*Verification, id string) ([]*Verification, error) {
	i := slices.IndexFunc(all, func(v *Verification) bool { return v.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("the backup %s is not in the repository", id)
	}
	needed := map[string]bool{id: true}
	for v := all[i]; v.backup.BasedOn != "" && !needed[v.backup.BasedOn]; v = all[i] {
		i = slices.IndexFunc(all, func(base *Verification) bool { return base.ID == v.backup.BasedOn })
		if i < 0 {
			break
		}
		needed[all[i].ID] = true
	}
	return slices.DeleteFunc(all, func(v *Verification) bool { return !needed[v.ID] }), nil
}

// check reads the data of the backup, if it has a description, and sets the
// result. It tells whether the repository still answers.
func (v *Verification) check(ctx context.Context, logger *slog.Logger, cfg *config.Config, repository *repo.Repo) (answers bool, err error) {
	var readErr error
	if v.Result == "" {
		logger.Info("verifying the backup", "database", v.Database, "id", v.ID, "stored-size", v.backup.StoredSize)
		readErr = repository.Read(ctx, cfg.Stanza, v.backup, io.Discard)
	}
	exists, existsErr := repository.BackupExists(ctx, cfg.Stanza, v.backup)
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("verify the backups: %w", err)
	}
	v.gone = existsErr == nil && !exists
	switch {
	case v.Result != "":
	case readErr == nil:
		v.Result = VerifyOK
	case errors.Is(readErr, storage.ErrChecksum):
		v.Result, v.Message = VerifyDamaged, "the checksum doesn't match"
	case errors.Is(readErr, repo.ErrUnreadable), errors.Is(readErr, fs.ErrPermission), existsErr != nil:
		// It tells nothing of the backup, which may be good.
		v.Result, v.Message = VerifyUnreadable, readErr.Error()
	case errors.Is(readErr, fs.ErrNotExist):
		v.Result, v.Message = VerifyDamaged, v.backup.Name+" is missing"
	default:
		v.Result, v.Message = VerifyDamaged, readErr.Error()
	}
	return existsErr == nil, nil
}

// withChains returns the results of the backups that are still there, where a
// good backup is unusable if one that it needs is not good, or unreadable if that
// is not known.
func withChains(all []*Verification) []Verification {
	type key struct{ database, id string }
	byID := make(map[key]*Verification, len(all))
	for _, v := range all {
		byID[key{v.Database, v.ID}] = v
	}
	results := make([]Verification, 0, len(all))
	for _, v := range all {
		if v.gone {
			continue
		}
		result := *v
		// No more steps than backups: a wrong description can make a loop.
		for base, steps := v, 0; v.Result == VerifyOK && result.Result != VerifyUnusable && base.backup.BasedOn != ""; steps++ {
			id := base.backup.BasedOn
			next, ok := byID[key{v.Database, id}]
			switch {
			case !ok || steps > len(all):
				result.Result, result.Message = VerifyUnusable, "it needs "+id+", which is not in the repository"
			case next.gone:
				// A backup goes after those that need it, so this one is gone too.
				v.gone = true
			case next.Result == VerifyUnreadable:
				// Go on: one before it may be damaged.
				if result.Result == VerifyOK {
					result.Result, result.Message = VerifyUnreadable, "it needs "+id+", which could not be read"
				}
			case next.Result != VerifyOK:
				result.Result, result.Message = VerifyUnusable, "it needs "+id
			}
			if v.gone {
				break
			}
			base = next
		}
		if !v.gone {
			results = append(results, result)
		}
	}
	return results
}
