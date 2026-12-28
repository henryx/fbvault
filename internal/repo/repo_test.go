package repo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateStanza(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repo")
	r := New(path)
	require.NoError(t, r.CreateStanza("fb01"))
	backup := filepath.Join(path, "backup", "fb01", "a-backup")
	require.NoError(t, os.WriteFile(backup, nil, 0o600))

	require.NoError(t, r.CreateStanza("fb01"))
	require.NoError(t, r.CreateStanza("fb02"))
	assert.FileExists(t, backup)
	assert.DirExists(t, filepath.Join(path, "backup", "fb02"))
}
