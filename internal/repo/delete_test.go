package repo

import (
	"os"
	"path/filepath"
	"slices"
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
	modes := []Backup{
		{ID: "L1", Mode: Logical, Type: Full}, {ID: "P1", Mode: Physical, Type: Full}, {ID: "A1", Mode: Archive, Type: Full},
		{ID: "L2", Mode: Logical, Type: Full}, {ID: "P1_I", Mode: Physical, Type: Incr, BasedOn: "P1"},
	}
	assert.Equal(t, []string{"L1"}, ids(Expired(modes, 1)), "each mode has its own count")
	orphan := Backup{ID: "F0_D", Type: Diff, BasedOn: "F0"}
	assert.Equal(t, []string{"F0_D"}, ids(Expired([]Backup{orphan, backups[0]}, 1)), "its full backup is missing")
	assert.Equal(t, []string{"F1_D"}, ids(DependsOn(backups, "F1")))
}

func TestIncrementalChains(t *testing.T) {
	// I1 and I2 follow F1, D follows F1, I3 follows D; F2 has I4.
	backups := []Backup{
		{ID: "F1", Type: Full}, {ID: "I1", Type: Incr, BasedOn: "F1"}, {ID: "I2", Type: Incr, BasedOn: "I1"},
		{ID: "D", Type: Diff, BasedOn: "F1"}, {ID: "I3", Type: Incr, BasedOn: "D"},
		{ID: "F2", Type: Full}, {ID: "I4", Type: Incr, BasedOn: "F2"},
	}
	for id, want := range map[string][]string{
		"F1": {"I1", "I2", "D", "I3"}, "I1": {"I2"}, "I2": {}, "D": {"I3"}, "F2": {"I4"},
	} {
		assert.Equal(t, want, ids(DependsOn(backups, id)), id)
	}
	assert.Equal(t, []string{"F1", "I1", "I2", "D", "I3"}, ids(Expired(backups, 1)))
	assert.Empty(t, Expired(backups, 2))
	assert.Equal(t, []string{"I2"}, ids(Expired(slices.Delete(slices.Clone(backups), 1, 2), 2)), "its base is missing")

	loop := []Backup{{ID: "A", Type: Incr, BasedOn: "B"}, {ID: "B", Type: Incr, BasedOn: "A"}}
	_, err := ChainOf(loop, loop[0])
	assert.Error(t, err)
}

func TestDelete(t *testing.T) {
	r := New(t.TempDir())
	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	var backups []Backup
	for hour := range 2 {
		b := Backup{Database: "Sales", Mode: Physical, Type: Full, Start: start.Add(time.Duration(hour) * time.Hour)}
		b.ID = NewID(Physical, Full, b.Start, "")
		b, err := r.Add(t.Context(), "fb01", b, storage.None, strings.NewReader("data"))
		require.NoError(t, err)
		backups = append(backups, b)
	}
	// A command that was killed left them.
	folder := r.store.location(databaseFolder("fb01", "Sales"))
	require.NoError(t, os.MkdirAll(filepath.Join(folder, ".deleted", "a"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(folder, ".new"), 0o750))

	require.NoError(t, r.Delete(t.Context(), "fb01", backups[0]))
	left, err := r.Backups(t.Context(), "fb01", "Sales")
	require.NoError(t, err)
	assert.Equal(t, backups[1:], left)
	entries, err := os.ReadDir(folder)
	require.NoError(t, err)
	assert.Len(t, entries, 1)

	require.Error(t, r.Delete(t.Context(), "fb01", backups[0]), "it is already deleted")
	require.NoError(t, r.Delete(t.Context(), "fb01", backups[1]))
	assert.NoDirExists(t, folder)
	assert.DirExists(t, r.store.location(stanzaFolder("fb01")))
}
