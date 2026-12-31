package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const lockedExtension = ".locked"

func (r *Repo) lockedFile(stanza, database string) string {
	return filepath.Join(r.jobFolder(stanza), folderName(database)+lockedExtension)
}

// MarkLocked records that FBVault is locking a database to copy its file, so
// that a later command can unlock it if this one is killed. guid is that of the
// lock, or empty before it is known. The caller must have the lock of the
// stanza.
func (r *Repo) MarkLocked(ctx context.Context, stanza, database, guid string) error {
	if err := replaceFile(r.lockedFile(stanza, database), []byte(guid)); err != nil {
		return fmt.Errorf("record that the database is locked: %w", err)
	}
	return nil
}

// Locked tells whether MarkLocked recorded a database, and with which GUID.
func (r *Repo) Locked(ctx context.Context, stanza, database string) (guid string, locked bool, err error) {
	data, err := os.ReadFile(r.lockedFile(stanza, database))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find whether the database is locked: %w", err)
	}
	return string(data), true, nil
}

// LockedDatabases returns the databases that MarkLocked recorded.
func (r *Repo) LockedDatabases(ctx context.Context, stanza string) ([]string, error) {
	entries, err := os.ReadDir(r.jobFolder(stanza))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the locked databases: %w", err)
	}
	var databases []string
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), lockedExtension)
		if !ok || strings.HasPrefix(name, ".") {
			continue // a file of something else, or one that is being written
		}
		database, err := url.PathUnescape(name) // the reverse of folderName
		if err != nil {
			return nil, fmt.Errorf("list the locked databases: %w", err)
		}
		databases = append(databases, database)
	}
	return databases, nil
}

// UnmarkLocked forgets what MarkLocked recorded.
func (r *Repo) UnmarkLocked(ctx context.Context, stanza, database string) error {
	if err := os.Remove(r.lockedFile(stanza, database)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("record that the database is unlocked: %w", err)
	}
	return nil
}
