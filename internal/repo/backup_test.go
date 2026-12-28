package repo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/storage"
)

func TestNewID(t *testing.T) {
	start := time.Date(2026, 12, 17, 16, 0, 0, 0, time.FixedZone("CET", 3600))
	full := NewID(Full, start, "")
	assert.Equal(t, "20261217-150000F", full)
	assert.Equal(t, "20261217-150000F_20261218-150000D", NewID(Diff, start.Add(24*time.Hour), full))
	assert.Equal(t, "20261217-150000F_20261219-150000I", NewID(Incr, start.Add(48*time.Hour), full))
}

func TestFolderName(t *testing.T) {
	for database, want := range map[string]string{
		"Sales":               "Sales",
		"/srv/data/my db.fdb": "%2Fsrv%2Fdata%2Fmy%20db.fdb",
		`C:\data\a.fdb`:       "C%3A%5Cdata%5Ca.fdb",
		"..":                  "%2E.",
		".new":                "%2Enew",
		"a%2Fb":               "a%252Fb",
		"è":                   "%C3%A8",
	} {
		assert.Equal(t, want, folderName(database))
	}
}

func TestAdd(t *testing.T) {
	path := t.TempDir()
	r := New(path)
	exists, err := r.StanzaExists("fb01")
	require.NoError(t, err)
	assert.False(t, exists)
	require.NoError(t, r.CreateStanza("fb01"))
	exists, err = r.StanzaExists("fb01")
	require.NoError(t, err)
	assert.True(t, exists)

	none, err := r.Backups("fb01", "Sales")
	require.NoError(t, err)
	assert.Empty(t, none)

	// A command that crashed left it.
	folder := filepath.Join(path, "backup", "fb01", "Sales")
	require.NoError(t, os.MkdirAll(filepath.Join(folder, ".new"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(folder, ".new", "database.nbk"), nil, 0o600))

	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	want := make([]Backup, 0, 3)
	// The second full backup sorts before the differential one of the first by
	// time, after it by ID.
	first := NewID(Full, start, "")
	for _, b := range []Backup{
		{ID: first, Type: Full, Start: start},
		{ID: NewID(Full, start.Add(time.Hour), ""), Type: Full, Start: start.Add(time.Hour)},
		{ID: NewID(Diff, start.Add(2*time.Hour), first), Type: Diff, BasedOn: first, Start: start.Add(2 * time.Hour)},
	} {
		b.Database, b.GUID, b.Server = "Sales", "{guid}", "test"
		added, err := r.Add(t.Context(), "fb01", b, storage.Zstd, strings.NewReader("data"))
		require.NoError(t, err)
		assert.Equal(t, int64(4), added.Size)
		want = append(want, added)
	}
	got, err := r.Backups("fb01", "Sales")
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestAddFails(t *testing.T) {
	r := New(t.TempDir())
	b := Backup{ID: "20261217-150000F", Database: "Sales"}
	_, err := r.Add(t.Context(), "fb01", b, storage.None, iotest.ErrReader(errors.New("read error")))
	require.ErrorContains(t, err, "read error")
	entries, err := os.ReadDir(r.databaseFolder("fb01", "Sales"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestBackupsWithoutDescription(t *testing.T) {
	r := New(t.TempDir())
	folder := filepath.Join(r.databaseFolder("fb01", "Sales"), "20261217-150000F")
	require.NoError(t, os.MkdirAll(folder, 0o750))
	_, err := r.Backups("fb01", "Sales")
	require.ErrorContains(t, err, "20261217-150000F")

	require.NoError(t, os.WriteFile(filepath.Join(folder, "backup.json"), []byte(`{"id": "other"}`), 0o600))
	_, err = r.Backups("fb01", "Sales")
	assert.ErrorContains(t, err, "other")
}

func TestChain(t *testing.T) {
	r := New(t.TempDir())
	_, err := r.Chain("fb01", "Sales", "")
	require.ErrorContains(t, err, "no backup")

	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	add := func(hours int, backupType, full, basedOn string) string {
		b := Backup{Database: "Sales", Type: backupType, BasedOn: basedOn, Start: start.Add(time.Duration(hours) * time.Hour)}
		b.ID = NewID(backupType, b.Start, full)
		_, err := r.Add(t.Context(), "fb01", b, storage.Gzip, strings.NewReader(b.ID))
		require.NoError(t, err)
		return b.ID
	}
	full1 := add(0, Full, "", "")
	full2 := add(1, Full, "", "")
	diff1 := add(2, Diff, full1, full1)
	incr1 := add(3, Incr, full1, diff1)
	incr2 := add(4, Incr, full1, incr1)
	orphan := add(-1, Diff, "20260101-000000F", "20260101-000000F")

	for id, want := range map[string][]string{
		"":    {full1, diff1, incr1, incr2},
		incr1: {full1, diff1, incr1},
		full1: {full1},
		full2: {full2},
		diff1: {full1, diff1},
	} {
		chain, err := r.Chain("fb01", "Sales", id)
		require.NoError(t, err)
		ids := []string{}
		for _, b := range chain {
			ids = append(ids, b.ID)
			var data strings.Builder
			require.NoError(t, r.Read(t.Context(), "fb01", b, &data))
			assert.Equal(t, b.ID, data.String())
			assert.FileExists(t, r.DataPath("fb01", b))
		}
		assert.Equal(t, want, ids, id)
	}
	_, err = r.Chain("fb01", "Sales", orphan)
	require.ErrorContains(t, err, "20260101-000000F is not in the repository")
	_, err = r.Chain("fb01", "Sales", "nosuch")
	assert.ErrorContains(t, err, "nosuch")
}
