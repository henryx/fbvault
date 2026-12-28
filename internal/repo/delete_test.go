package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/storage"
)

func ids(backups []Backup) []string {
	result := []string{}
	for _, b := range backups {
		result = append(result, b.ID)
	}
	return result
}

func TestExpired(t *testing.T) {
	// F1, F2, a differential backup of F1 made after F2, one of F2, F3.
	backups := []Backup{
		{ID: "F1", Type: Full}, {ID: "F2", Type: Full}, {ID: "F1_D", Type: Diff, BasedOn: "F1"},
		{ID: "F2_D", Type: Diff, BasedOn: "F2"}, {ID: "F3", Type: Full},
	}
	for keep, want := range map[int][]string{
		1: {"F1", "F2", "F1_D", "F2_D"},
		2: {"F1", "F1_D"},
		3: {},
		9: {},
	} {
		assert.Equal(t, want, ids(Expired(backups, keep)), "keep %d", keep)
	}
	assert.Empty(t, Expired(nil, 1))
	orphan := Backup{ID: "F0_D", Type: Diff, BasedOn: "F0"}
	assert.Equal(t, []string{"F0_D"}, ids(Expired([]Backup{orphan, backups[0]}, 1)), "its full backup is missing")
	assert.Equal(t, []string{"F1_D"}, ids(DependsOn(backups, "F1")))
}

func TestDelete(t *testing.T) {
	r := New(t.TempDir())
	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	var backups []Backup
	for hour := range 2 {
		b := Backup{Database: "Sales", Type: Full, Start: start.Add(time.Duration(hour) * time.Hour)}
		b.ID = NewID(b.Start, "")
		b, err := r.Add(t.Context(), "fb01", b, storage.None, strings.NewReader("data"))
		require.NoError(t, err)
		backups = append(backups, b)
	}
	// A command that was killed left them.
	folder := r.databaseFolder("fb01", "Sales")
	require.NoError(t, os.MkdirAll(filepath.Join(folder, ".deleted", "a"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(folder, ".new"), 0o750))

	require.NoError(t, r.Delete("fb01", backups[0]))
	left, err := r.Backups("fb01", "Sales")
	require.NoError(t, err)
	assert.Equal(t, backups[1:], left)
	entries, err := os.ReadDir(folder)
	require.NoError(t, err)
	assert.Len(t, entries, 1)

	require.Error(t, r.Delete("fb01", backups[0]), "it is already deleted")
	require.NoError(t, r.Delete("fb01", backups[1]))
	assert.NoDirExists(t, folder)
	assert.DirExists(t, r.stanzaFolder("fb01"))
}
