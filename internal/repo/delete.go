package repo

import (
	"context"
	"fmt"
)

// Delete deletes a backup. It disappears from the repository at once, even if
// the command is then interrupted. The caller must have the lock of the stanza,
// and delete the backups that need this one before it.
func (r *Repo) Delete(ctx context.Context, stanza string, b Backup) error {
	if err := r.store.delete(ctx, databaseFolder(stanza, b.Database), b.ID); err != nil {
		return fmt.Errorf("delete the backup %s: %w", b.ID, err)
	}
	return nil
}
