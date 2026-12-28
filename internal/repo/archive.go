package repo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"fbvault/internal/storage"
)

func (r *Repo) lockedFile(stanza, database string) string {
	return filepath.Join(r.jobFolder(stanza), folderName(database)+".locked")
}

// MarkLocked records that FBVault is locking a database to copy its file, so
// that a later command can unlock it if this one is killed. guid is that of the
// lock, or empty before it is known. The caller must have the lock of the
// stanza.
func (r *Repo) MarkLocked(stanza, database, guid string) (err error) {
	path := r.lockedFile(stanza, database)
	temporary := filepath.Join(filepath.Dir(path), "."+filepath.Base(path))
	defer func() {
		if err != nil {
			err = fmt.Errorf("record that the database is locked: %w", err)
		}
	}()
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640) //nolint:gosec // in the repository
	if err != nil {
		return err
	}
	_, err = file.WriteString(guid)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return storage.SyncFolder(filepath.Dir(path))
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
