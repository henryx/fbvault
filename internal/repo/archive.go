package repo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func (r *Repo) lockedFile(stanza, database string) string {
	return filepath.Join(r.jobFolder(stanza), folderName(database)+".locked")
}

// MarkLocked records that FBVault is locking a database to copy its file, so
// that a later command can unlock it if this one is killed. guid is that of the
// lock, or empty before it is known. The caller must have the lock of the
// stanza.
func (r *Repo) MarkLocked(stanza, database, guid string) error {
	if err := replaceFile(r.lockedFile(stanza, database), []byte(guid)); err != nil {
		return fmt.Errorf("record that the database is locked: %w", err)
	}
	return nil
}

// Locked tells whether MarkLocked recorded a database, and with which GUID.
func (r *Repo) Locked(stanza, database string) (guid string, locked bool, err error) {
	data, err := os.ReadFile(r.lockedFile(stanza, database))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find whether the database is locked: %w", err)
	}
	return string(data), true, nil
}

// UnmarkLocked forgets what MarkLocked recorded.
func (r *Repo) UnmarkLocked(stanza, database string) error {
	if err := os.Remove(r.lockedFile(stanza, database)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("record that the database is unlocked: %w", err)
	}
	return nil
}
