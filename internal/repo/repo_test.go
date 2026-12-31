package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/storage"
)

func TestCreateStanza(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repo")
	r := New(path)
	require.NoError(t, r.CreateStanza(t.Context(), "fb01"))
	backup := filepath.Join(path, "backup", "fb01", "a-backup")
	require.NoError(t, os.WriteFile(backup, nil, 0o600))

	require.NoError(t, r.CreateStanza(t.Context(), "fb01"))
	require.NoError(t, r.CreateStanza(t.Context(), "fb02"))
	assert.FileExists(t, backup)
	assert.DirExists(t, filepath.Join(path, "backup", "fb02"))
}

// A folder that can be written but not read can't be synced: the error shows
// that the parent of a new folder is.
func TestNewFoldersAreSynced(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every folder")
	}
	unreadable := func(t *testing.T, folder string, do func()) {
		t.Helper()
		require.NoError(t, os.Chmod(folder, 0o300))
		defer func() { require.NoError(t, os.Chmod(folder, 0o700)) }() //nolint:gosec // a folder
		do()
	}
	t.Run("stanza", func(t *testing.T) {
		parent := t.TempDir()
		r := New(filepath.Join(parent, "repo"))
		unreadable(t, parent, func() { require.ErrorContains(t, r.CreateStanza(t.Context(), "fb01"), "sync") })
		require.NoError(t, r.CreateStanza(t.Context(), "fb01"))
		unreadable(t, filepath.Join(parent, "repo", "backup"), func() {
			require.NoError(t, r.CreateStanza(t.Context(), "fb01"), "nothing is new")
			require.ErrorContains(t, r.CreateStanza(t.Context(), "fb02"), "sync")
		})
	})
	t.Run("database", func(t *testing.T) {
		r := New(t.TempDir())
		require.NoError(t, r.CreateStanza(t.Context(), "fb01"))
		add := func(id, database string) error {
			_, err := r.Add(t.Context(), "fb01", Backup{ID: id, Database: database, Type: Full}, storage.None, strings.NewReader("data"))
			return err
		}
		require.NoError(t, add("1F", "Sales"))
		unreadable(t, r.store.location(stanzaFolder("fb01")), func() {
			require.NoError(t, add("2F", "Sales"), "nothing is new")
			require.ErrorContains(t, add("1F", "HR"), "sync")
		})
		backups, err := r.Backups(t.Context(), "fb01", "HR")
		require.NoError(t, err)
		assert.Empty(t, backups, "it fails before it stores the backup")
	})
}

func TestCreateStanzaOverFile(t *testing.T) {
	path := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(path, "backup"), nil, 0o600))
	require.ErrorContains(t, New(path).CreateStanza(t.Context(), "fb01"), "not a directory")
	require.NoError(t, os.Remove(filepath.Join(path, "backup")))
	require.NoError(t, os.Mkdir(filepath.Join(path, "backup"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "backup", "fb01"), nil, 0o600))
	require.ErrorContains(t, New(path).CreateStanza(t.Context(), "fb01"), "not a directory")
}
