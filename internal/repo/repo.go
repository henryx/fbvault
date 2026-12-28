// Package repo keeps the backups in the repository, a folder with this layout:
//
//	backup/<stanza>/<database>/<ID>/  a backup: backup.json describes it, and
//	                                  database.nbk (.zst, .gz) is its data
//	job/<stanza>/                     the last jobs, a JSON file for each
//	lock/<stanza>.lock                the lock of a stanza, unless it is elsewhere
package repo

import (
	"fmt"
	"os"
	"path/filepath"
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

// CreateStanza creates the folders of a stanza. It keeps what they have if they
// exist.
func (r *Repo) CreateStanza(stanza string) error {
	if err := os.MkdirAll(r.stanzaFolder(stanza), 0o750); err != nil {
		return fmt.Errorf("create the stanza in the repository: %w", err)
	}
	return nil
}
