//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

func TestDeleteAndExpire(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		repo := t.TempDir()
		env := settings(fb, "delete01", repo)
		createDatabase(t, fb, "DeleteA")
		createDatabase(t, fb, "DeleteB")
		folderA := filepath.Join(repo, "backup", "delete01", "DeleteA")
		folderB := filepath.Join(repo, "backup", "delete01", "DeleteB")
		run := func(code int, args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, code, r.code, r.stderr)
			return r
		}
		run(0, "stanza-create")
		for _, kind := range []string{"full", "diff", "diff", "full", "diff", "full"} {
			run(0, "backup", "--db", "DeleteA", "--type", kind)
		}
		run(0, "backup", "--db", "DeleteB", "--type", "full")
		run(0, "backup", "--db", "DeleteB", "--type", "full")
		// By name: the first full backup, its two differential ones, the second
		// full one, its differential one, the third full one.
		ids := backups(t, folderA)
		require.Len(t, ids, 6)

		// delete
		r := run(1, "delete", "--db", "DeleteA", "--set", ids[0])
		assert.Contains(t, r.stderr, ids[1])
		assert.Contains(t, r.stderr, ids[2])
		assert.Contains(t, r.stderr, "--cascade")
		r = run(1, "delete", "--db", "DeleteA", "--set", "20000101-000000F")
		assert.Contains(t, r.stderr, "20000101-000000F")
		assert.Equal(t, ids, backups(t, folderA))
		r = run(0, "delete", "--db", "DeleteA", "--set", ids[1])
		assert.Empty(t, r.stdout)
		assert.Equal(t, append([]string{ids[0]}, ids[2:]...), backups(t, folderA))
		run(0, "delete", "-d", "DeleteA", "-s", ids[0], "-c")
		assert.Equal(t, ids[3:], backups(t, folderA))

		// expire
		r = run(2, "expire")
		assert.Contains(t, r.stderr, "repo-retention-full")
		r = run(0, "-F", "1", "expire", "--dry-run")
		rows := table(r.stdout)
		require.Len(t, rows, 4)
		assert.Equal(t, []string{ids[3], ids[4]}, []string{rows[1][1], rows[2][1]})
		assert.Equal(t, "DeleteB", rows[3][0])
		assert.Equal(t, ids[3:], backups(t, folderA))

		run(0, "-F", "2", "expire")
		assert.Equal(t, ids[3:], backups(t, folderA))
		r = run(0, "-F", "1", "expire", "--db", "DeleteA")
		assert.Empty(t, r.stdout)
		assert.Equal(t, ids[5:], backups(t, folderA))
		assert.Len(t, backups(t, folderB), 2, "another database")
		run(0, "-F", "1", "expire")
		assert.Len(t, backups(t, folderB), 1)

		// The backups left are still good, and the next differential one too.
		run(0, "backup", "--db", "DeleteA")
		assert.Len(t, backups(t, folderA), 2)
		run(0, "restore", "--db", "DeleteA", "--target", "/var/lib/firebird/data/delete-restored.fdb")
		assertRows(t, fb, "/var/lib/firebird/data/delete-restored.fdb", 0)

		// Without a full backup, diff makes one.
		run(0, "delete", "--db", "DeleteB", "--set", backups(t, folderB)[0])
		assert.Empty(t, backups(t, folderB))
		assert.Contains(t, run(0, "backup", "--db", "DeleteB").stderr, "level=WARN")
	})
}

func TestExpireAuto(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		repo := t.TempDir()
		env := settings(fb, "auto01", repo)
		createDatabase(t, fb, "AutoA")
		createDatabase(t, fb, "AutoB")
		folderA := filepath.Join(repo, "backup", "auto01", "AutoA")
		folderB := filepath.Join(repo, "backup", "auto01", "AutoB")
		run := func(code int, args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, code, r.code, r.stderr)
			return r
		}
		run(0, "stanza-create")
		for range 2 {
			run(0, "-F", "1", "backup", "--db", "AutoA", "--type", "full")
			run(0, "-F", "1", "backup", "--db", "AutoB", "--type", "full")
		}
		ids := backups(t, folderA)
		require.Len(t, ids, 2, "the retention alone deletes nothing")

		run(2, "-E", "backup", "--db", "AutoA")
		run(1, "-E", "-F", "1", "backup", "--db", "NoSuchDatabase", "--type", "full")
		assert.Equal(t, ids, backups(t, folderA), "a failed backup deletes nothing")

		run(0, "-E", "-F", "1", "backup", "--db", "AutoA", "--type", "full")
		left := backups(t, folderA)
		require.Len(t, left, 1)
		assert.NotContains(t, ids, left[0])
		assert.Len(t, backups(t, folderB), 2, "another database")

		// An old backup that can't be deleted: the new one is stored all the
		// same, and so are the next ones. Nothing else expires until then.
		stuck := filepath.Join(folderB, backups(t, folderB)[0])
		require.NoError(t, os.Chmod(stuck, 0o500))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(folderB, ".deleted"), 0o700) })
		for i := range 2 {
			r := run(1, "-E", "-F", "2", "backup", "--db", "AutoB", "--type", "full")
			stored := table(run(0, "list", "--db", "AutoB").stdout)
			require.Len(t, stored, 3+i, "the header and the backups")
			newest := stored[len(stored)-1][1]
			assert.Contains(t, r.stderr, newest+" is stored")
			job := table(run(0, "status").stdout)[1]
			assert.Equal(t, []string{"completed", newest}, []string{job[3], job[5]})
		}
		require.NoError(t, os.Chmod(filepath.Join(folderB, ".deleted"), 0o700))
		run(0, "-E", "-F", "1", "backup", "--db", "AutoB", "--type", "full")
		assert.Len(t, backups(t, folderB), 1)
	})
}
