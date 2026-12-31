// Package repo keeps the backups in the repository, a folder with this layout:
//
//	backup/<stanza>/<database>/<ID>/  a backup: backup.json describes it, and
//	                                  database.nbk (.zst, .gz) is its data
//	job/<stanza>/                     the last jobs, a JSON file for each
//	lock/<stanza>.lock                the lock of a stanza, unless it is elsewhere
package repo

import (
	"context"
	"fmt"
	"path/filepath"
)

const lockFolder = "lock"

// Repo is a repository.
type Repo struct {
	store store
}

// New returns the repository in the folder path, which may not exist yet.
func New(path string) *Repo {
	return &Repo{store: localStore{path}}
}

// LockFolder returns the folder of the stanza locks in the repository.
func (r *Repo) LockFolder() string {
	return filepath.FromSlash(r.store.location(lockFolder))
}

// CreateLockFolder creates the folder of the stanza locks, if it is missing, and
// so that of the repository.
func (r *Repo) CreateLockFolder(ctx context.Context) error {
	if err := r.store.createFolder(ctx, lockFolder); err != nil {
		return fmt.Errorf("create the repository: %w", err)
	}
	return nil
}

// CreateStanza creates the folders of a stanza. It keeps what they have if they
// exist.
func (r *Repo) CreateStanza(ctx context.Context, stanza string) error {
	if err := r.store.createFolder(ctx, stanzaFolder(stanza)); err != nil {
		return fmt.Errorf("create the stanza in the repository: %w", err)
	}
	return nil
}
