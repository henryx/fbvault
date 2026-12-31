//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// describeBackup writes a full backup with only its description.
func describeBackup(t *testing.T, repo, database, id, start string) {
	t.Helper()
	folder := filepath.Join(repo, "backup", "fb01", database, id)
	require.NoError(t, os.MkdirAll(folder, 0o750))
	info := fmt.Sprintf(`{"id": %q, "mode": "physical", "type": "full", "database": %q, "start": %q, "stop": %q, "file": "database.nbk"}`,
		id, database, start, start)
	require.NoError(t, os.WriteFile(filepath.Join(folder, "backup.json"), []byte(info), 0o600))
}

func damage(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Truncate(path, 0))
}

func column(r result, n int) []string {
	values := []string{}
	for _, row := range table(r.stdout)[1:] {
		values = append(values, row[n])
	}
	return values
}

func TestDamagedDescription(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	const first, second, third = "20261201-100000F", "20261202-100000F", "20261203-100000F"
	for _, database := range []string{"HR", "Sales"} {
		describeBackup(t, repo, database, first, "2026-12-01T10:00:00Z")
		describeBackup(t, repo, database, second, "2026-12-02T10:00:00Z")
		describeBackup(t, repo, database, third, "2026-12-03T10:00:00Z")
	}
	damaged := filepath.Join(repo, "backup", "fb01", "Sales", second, "backup.json")
	damage(t, damaged)
	run := func(code int, args ...string) result {
		t.Helper()
		r := fbvault(t, append([]string{"-N", "fb01", "-D", "u@h", "-P", "/spool", "-R", repo, "-F", "1"}, args...)...)
		require.Equal(t, code, r.code, r.stderr)
		return r
	}

	r := run(0, "list")
	assert.Equal(t, []string{first, second, third, first, third}, column(r, 1))
	assert.Contains(t, r.stderr, "level=WARN")
	assert.Contains(t, r.stderr, damaged)
	assert.Empty(t, run(0, "list", "--db", "HR").stderr)

	r = run(1, "restore", "--db", "Sales", "--list-files")
	assert.Contains(t, r.stderr, damaged)
	assert.Contains(t, r.stderr, "--set")
	assert.Contains(t, run(0, "restore", "--db", "Sales", "--set", third, "--list-files").stdout, third)
	assert.Contains(t, run(1, "restore", "--db", "Sales", "--set", second, "--list-files").stderr, damaged)

	// It may need the others.
	r = run(1, "expire", "--dry-run")
	assert.Equal(t, []string{"HR", "HR"}, column(r, 0))
	assert.Contains(t, r.stderr, damaged)
	assert.Contains(t, run(1, "expire").stderr, damaged)
	assert.Equal(t, []string{"HR", "Sales", "Sales"}, column(run(0, "list"), 0))
	assert.Contains(t, run(1, "delete", "--db", "Sales", "--set", first).stderr, second)

	run(0, "delete", "--db", "Sales", "--set", second)
	r = run(0, "list")
	assert.Empty(t, r.stderr)
	assert.Equal(t, []string{third, first, third}, column(r, 1))
	run(0, "expire")
	assert.Equal(t, []string{third, third}, column(run(0, "list"), 1))
}

// A backup is a folder: a file that someone left there is not a damaged one.
func TestStrayFile(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	const first, second = "20261201-100000F", "20261202-100000F"
	for _, database := range []string{"HR", "Sales"} {
		describeBackup(t, repo, database, first, "2026-12-01T10:00:00Z")
		describeBackup(t, repo, database, second, "2026-12-02T10:00:00Z")
	}
	stray := filepath.Join(repo, "backup", "fb01", "Sales", "notes.txt")
	require.NoError(t, os.WriteFile(stray, []byte("notes"), 0o600))
	run := func(code int, args ...string) result {
		t.Helper()
		r := fbvault(t, append([]string{"-N", "fb01", "-R", repo, "-F", "1"}, args...)...)
		require.Equal(t, code, r.code, r.stderr)
		return r
	}

	r := run(0, "list")
	assert.Empty(t, r.stderr)
	assert.Equal(t, []string{first, second, first, second}, column(r, 1))
	assert.Contains(t, run(0, "restore", "--db", "Sales", "--list-files").stdout, second)
	// These backups have no data.
	assert.Equal(t, []string{first, second, first, second}, column(run(1, "verify"), 1))
	run(0, "expire")
	assert.Equal(t, []string{second, second}, column(run(0, "list"), 1))
	run(0, "delete", "--db", "Sales", "--set", second)
	assert.Equal(t, []string{"HR"}, column(run(0, "list"), 0))
	assert.FileExists(t, stray)
}

func TestDamagedJob(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	jobs := filepath.Join(repo, "job", "fb01")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "backup", "fb01"), 0o750))
	require.NoError(t, os.MkdirAll(jobs, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(jobs, "20261201-100000.000000000.json"),
		[]byte(`{"command": "backup", "database": "Sales", "state": "completed", "started": "2026-12-01T10:00:00Z"}`), 0o600))
	damaged := filepath.Join(jobs, "20261202-100000.000000000.json")
	require.NoError(t, os.WriteFile(damaged, nil, 0o600))
	args := []string{"-N", "fb01", "-D", "u@h", "-P", "/spool", "-R", repo}

	r := fbvault(t, append(args, "status")...)
	require.Equal(t, 0, r.code, r.stderr)
	assert.Equal(t, []string{"Sales"}, column(r, 2))
	assert.Contains(t, r.stderr, "level=WARN")
	assert.Contains(t, r.stderr, damaged)

	r = fbvault(t, append(args, "cancel")...)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "no backup or restore of the stanza fb01 is running")
}

func TestBackupWithDamagedDescription(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		repo := t.TempDir()
		env := settings(fb, "damaged01", repo)
		createDatabase(t, fb, "Damaged")
		folder := filepath.Join(repo, "backup", "damaged01", "Damaged")
		run := func(code int, args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, code, r.code, r.stderr)
			return r
		}
		run(0, "stanza-create")
		run(0, "backup", "--db", "Damaged", "--type", "full")
		run(0, "backup", "--db", "Damaged", "--type", "full")
		ids := backups(t, folder)
		damage(t, filepath.Join(folder, ids[0], "backup.json"))

		assert.Contains(t, run(0, "backup", "--db", "Damaged", "--type", "diff").stderr, ids[0])
		run(0, "backup", "--db", "Damaged", "--type", "incr")
		assert.Contains(t, run(1, "-E", "-F", "1", "backup", "--db", "Damaged", "--type", "full").stderr, "is stored")
		assert.Len(t, backups(t, folder), 5)

		listed := column(run(0, "list"), 1)
		require.Len(t, listed, 4)
		target := "/var/lib/firebird/data/damaged-restored.fdb"
		run(1, "restore", "--db", "Damaged", "--target", target)
		run(0, "restore", "--db", "Damaged", "--set", listed[2], "--target", target)
		assertRows(t, fb, target, 0)

		run(0, "delete", "--db", "Damaged", "--set", ids[0])
		run(0, "-F", "1", "expire")
		assert.Equal(t, listed[3:], backups(t, folder))
	})
}
