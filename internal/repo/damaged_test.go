package repo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeInfo(t *testing.T, r *Repo, database, id, content string) string {
	t.Helper()
	path := filepath.Join(r.store.location(databaseFolder("fb01", database)), id, infoFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestDamagedBackups(t *testing.T) {
	const good = `{"id": "F2", "type": "full"}`
	for name, content := range map[string]string{
		"empty": "", "part": `{"id": "F1"`, "zeros": "\x00\x00", "of another": good,
	} {
		t.Run(name, func(t *testing.T) {
			r := New(t.TempDir())
			path := writeInfo(t, r, "/data/a b.fdb", "F1", content)
			writeInfo(t, r, "/data/a b.fdb", "F2", good)
			writeInfo(t, r, "HR", "F2", good)

			backups, err := r.AllBackups(t.Context(), "fb01")
			require.ErrorContains(t, err, path)
			assert.Equal(t, []string{"F2", "F2"}, ids(backups))
			damaged := DamagedIn(err)
			require.Len(t, damaged, 1)
			assert.Equal(t, []string{"/data/a b.fdb", "F1", path}, []string{damaged[0].Database, damaged[0].ID, damaged[0].Path})

			_, err = r.Backups(t.Context(), "fb01", "HR")
			require.NoError(t, err)
			_, err = r.Chain(t.Context(), "fb01", "/data/a b.fdb", "")
			require.ErrorContains(t, err, "--set")
			chain, err := r.Chain(t.Context(), "fb01", "/data/a b.fdb", "F2")
			require.NoError(t, err)
			assert.Equal(t, []string{"F2"}, ids(chain))
		})
	}
}

// Without its description, but with its folder.
func TestMissingDescription(t *testing.T) {
	r := New(t.TempDir())
	require.NoError(t, os.Remove(writeInfo(t, r, "Sales", "F1", "")))
	writeInfo(t, r, "Sales", "D1", `{"id": "D1", "type": "diff", "based-on": "F1"}`)
	_, err := r.Backups(t.Context(), "fb01", "Sales")
	assert.Len(t, DamagedIn(err), 1)
	_, err = r.Chain(t.Context(), "fb01", "Sales", "D1")
	assert.Len(t, DamagedIn(err), 1, "the error tells why the chain is not complete")
}

// A file is not a backup, but a link to the folder of one is.
func TestStrayFile(t *testing.T) {
	r := New(t.TempDir())
	writeInfo(t, r, "Sales", "F1", `{"id": "F1", "type": "full"}`)
	elsewhere := filepath.Dir(writeInfo(t, r, "HR", "F2", `{"id": "F2", "type": "full"}`))
	folder := r.store.location(databaseFolder("fb01", "Sales"))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "notes.txt"), nil, 0o600))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(folder, "F2")))

	backups, err := r.Backups(t.Context(), "fb01", "Sales")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"F1", "F2"}, ids(backups))
}

func TestDamagedJobs(t *testing.T) {
	r := New(t.TempDir())
	// It was killed: its record says that it is running.
	killed, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
	require.NoError(t, err)
	require.NoError(t, killed.lock.Release(t.Context()))
	j, err := r.StartJob(t.Context(), "fb01", "backup", "Sales")
	require.NoError(t, err)
	path := filepath.Join(r.store.location(jobFolder("fb01")), j.name+jobExtension)
	require.NoError(t, os.Truncate(path, 0))

	// The lock is of the damaged one.
	jobs, err := r.Jobs(t.Context(), "fb01")
	require.Len(t, DamagedIn(err), 1)
	assert.Equal(t, path, DamagedIn(err)[0].Path)
	require.Len(t, jobs, 1)
	assert.Equal(t, Interrupted, jobs[0].State)

	require.NoError(t, j.Finish(t.Context(), Completed, ""))
	jobs, err = r.Jobs(t.Context(), "fb01")
	require.NoError(t, err)
	assert.Len(t, jobs, 2)
}

func TestOnlyDamagedBackups(t *testing.T) {
	r := New(t.TempDir())
	writeInfo(t, r, "Sales", "F1", "")
	_, err := r.Chain(t.Context(), "fb01", "Sales", "F1")
	assert.Len(t, DamagedIn(err), 1)
	_, err = r.Chain(t.Context(), "fb01", "Sales", "nosuch")
	assert.ErrorContains(t, err, "the backup nosuch is not in the repository")
}
