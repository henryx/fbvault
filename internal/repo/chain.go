package repo

import (
	"fmt"
	"slices"
)

// Chain returns the backups to restore, in order, for the one with an ID, or
// for the latest one if id is empty.
func (r *Repo) Chain(stanza, database, id string) ([]Backup, error) {
	backups, err := r.Backups(stanza, database)
	if err != nil {
		return nil, err
	}
	if len(backups) == 0 {
		return nil, fmt.Errorf("no backup of %s in the repository", database)
	}
	last := backups[len(backups)-1]
	if id != "" {
		i := slices.IndexFunc(backups, func(b Backup) bool { return b.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("the backup %s is not in the repository", id)
		}
		last = backups[i]
	}
	return ChainOf(backups, last)
}

// ChainOf returns the backups that one of the backups of a database needs, the
// full one first and that one last. The position of each is its nbackup level.
func ChainOf(backups []Backup, last Backup) ([]Backup, error) {
	chain, missing := index(backups).chain(last)
	if missing != "" {
		return nil, fmt.Errorf("the backup %s needs another one: the backup %s is not in the repository", last.ID, missing)
	}
	return chain, nil
}

// DependsOn returns the backups that need the one with an ID, directly or not.
func DependsOn(backups []Backup, id string) []Backup {
	byID := index(backups)
	var dependents []Backup
	for _, b := range backups {
		chain, missing := byID.chain(b)
		needs := missing == id || slices.ContainsFunc(chain, func(base Backup) bool { return base.ID == id })
		if b.ID != id && needs {
			dependents = append(dependents, b)
		}
	}
	return dependents
}

// Expired returns which of the backups of a database, by start time, to delete
// to keep only the last full ones of each mode, as many as keep, and those that
// need them.
func Expired(backups []Backup, keep int) []Backup {
	kept := make(map[string]bool)
	count := make(map[string]int) // by mode
	for _, b := range slices.Backward(backups) {
		if b.Type == Full && count[b.Mode] < keep {
			count[b.Mode]++
			kept[b.ID] = true
		}
	}
	byID := index(backups)
	var expired []Backup
	for _, b := range backups {
		if chain, missing := byID.chain(b); missing != "" || !kept[chain[0].ID] {
			expired = append(expired, b)
		}
	}
	return expired
}

// backupIndex has the backups of a database by ID.
type backupIndex map[string]Backup

func index(backups []Backup) backupIndex {
	byID := make(backupIndex, len(backups))
	for _, b := range backups {
		byID[b.ID] = b
	}
	return byID
}

// chain returns the backups that last needs, in the order to restore them, and
// last itself. If one isn't there, missing is its ID and the chain starts after
// it.
func (x backupIndex) chain(last Backup) (chain []Backup, missing string) {
	chain = []Backup{last}
	for b := last; b.BasedOn != ""; {
		base, ok := x[b.BasedOn]
		// More backups than there are: a damaged description makes a loop.
		if !ok || len(chain) > len(x) {
			missing = b.BasedOn
			break
		}
		chain = append(chain, base)
		b = base
	}
	slices.Reverse(chain)
	return chain, missing
}
