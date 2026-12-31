// Package repo keeps the backups in the repository, a folder with this layout:
//
//	backup/<stanza>/<database>/<ID>/  a backup: backup.json describes it, and
//	                                  database.nbk (.zst, .gz) is its data
//	job/<stanza>/                     the last jobs, a JSON file for each
//	lock/<stanza>.lock                the lock of a stanza, unless it is elsewhere
package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"fbvault/internal/storage"
)

// Repo is a repository in a local folder.
type Repo struct {
	path string
}

// New returns the repository in the folder path, which may not exist yet.
func New(path string) *Repo {
	return &Repo{path: path}
}

// LockFolder returns the folder of the stanza locks in the repository.
func (r *Repo) LockFolder() string {
	return filepath.Join(r.path, "lock")
}

// CreateLockFolder creates the folder of the stanza locks, if it is missing, and
// so that of the repository.
func (r *Repo) CreateLockFolder(ctx context.Context) error {
	if err := makeFolder(r.LockFolder()); err != nil {
		return fmt.Errorf("create the repository: %w", err)
	}
	return nil
}

// CreateStanza creates the folders of a stanza. It keeps what they have if they
// exist.
func (r *Repo) CreateStanza(ctx context.Context, stanza string) error {
	if err := makeFolder(r.stanzaFolder(stanza)); err != nil {
		return fmt.Errorf("create the stanza in the repository: %w", err)
	}
	return nil
}

// makeFolder creates a folder, and those above it, if they are missing. The new
// ones survive a crash of the system: it syncs the folder that each is in.
func makeFolder(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(path, 0o750) // creates nothing, but fails if path is a file
	}
	parent := filepath.Dir(path)
	if err := makeFolder(parent); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return storage.SyncFolder(parent)
}
