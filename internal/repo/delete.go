package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"fbvault/internal/storage"
)

const deletedBackup = ".deleted" // the backup being deleted

// Delete deletes a backup. It disappears from the repository at once, even if
// the command is then interrupted. The caller must have the lock of the stanza,
// and delete the backups that need this one before it.
func (r *Repo) Delete(ctx context.Context, stanza string, b Backup) error {
	folder := r.databaseFolder(stanza, b.Database)
	if err := cleanFolder(folder); err != nil {
		return err
	}
	deleted := filepath.Join(folder, deletedBackup)
	if err := os.Rename(filepath.Join(folder, b.ID), deleted); err != nil {
		return fmt.Errorf("delete the backup %s: %w", b.ID, err)
	}
	if err := storage.SyncFolder(folder); err != nil {
		return err
	}
	if err := os.RemoveAll(deleted); err != nil {
		return fmt.Errorf("delete the backup %s: %w", b.ID, err)
	}
	// The folder of a database goes with its last backup.
	err := os.Remove(folder)
	if err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("delete the folder of %s: %w", b.Database, err)
	}
	return nil
}

// cleanFolder deletes from the folder of a database what a command that was
// killed left: a backup half stored or half deleted.
func cleanFolder(folder string) error {
	for _, name := range []string{newBackup, deletedBackup} {
		if err := os.RemoveAll(filepath.Join(folder, name)); err != nil {
			return fmt.Errorf("delete an incomplete backup: %w", err)
		}
	}
	return nil
}
