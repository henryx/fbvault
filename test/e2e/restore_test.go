//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// assertRows checks how many rows the table T of a database has.
func assertRows(t *testing.T, fb *services.Firebird, database string, want int) {
	t.Helper()
	out, err := fb.SQL(t.Context(), database, "set heading off; select 'rows=' || count(*) from t;")
	require.NoError(t, err)
	assert.Contains(t, out+" ", "rows="+strconv.Itoa(want)+" ")
}

func TestRestore(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const (
			stanza = "restore01"
			folder = "/var/lib/firebird/data/"
		)
		repo := t.TempDir()
		env := settings(fb, stanza, repo)
		original := createDatabase(t, fb, "Restore")
		run := func(args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			cleanSpool(t, fb, stanza)
			return r
		}
		restore := func(args ...string) result {
			t.Helper()
			return run(append([]string{"restore", "--db", "Restore"}, args...)...)
		}
		require.Equal(t, 0, run("stanza-create").code)

		r := restore()
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "no backup")

		// A backup with 1 row, 2 rows, and so on.
		for _, args := range [][]string{
			{"--type", "full", "--compress-type", "zst"},
			{"--type", "diff", "--compress-type", "gz"},
			{"--type", "diff", "--compress-type", "none"},
		} {
			addRow(t, fb, "Restore")
			r := run(append([]string{"backup", "--db", "Restore"}, args...)...)
			require.Equal(t, 0, r.code, r.stderr)
		}
		addRow(t, fb, "Restore") // in no backup
		stored := filepath.Join(repo, "backup", stanza, "Restore")
		ids := backups(t, stored)
		require.Len(t, ids, 3)

		for i, id := range ids {
			target := folder + "restore-set" + strconv.Itoa(i) + ".fdb"
			r := restore("--set", id, "--target", target)
			require.Equal(t, 0, r.code, r.stderr)
			assert.Empty(t, r.stdout)
			assertRows(t, fb, target, i+1)
		}
		r = restore("-t", folder+"restore-latest.fdb")
		require.Equal(t, 0, r.code, r.stderr)
		assertRows(t, fb, folder+"restore-latest.fdb", 3)

		// It never overwrites a database.
		for _, args := range [][]string{nil, {"--target", folder + "restore-set0.fdb"}} {
			r = restore(args...)
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, "exists")
		}
		assertRows(t, fb, "Restore", 4)
		assertRows(t, fb, folder+"restore-set0.fdb", 1)

		// The default target is where the database was.
		out, err := fb.Exec(t.Context(), "rm", original)
		require.NoError(t, err, out)
		r = restore()
		require.Equal(t, 0, r.code, r.stderr)
		assertRows(t, fb, original, 3)

		// A restored database can be backed up again.
		r = run("backup", "--db", "Restore", "--type", "full")
		require.Equal(t, 0, r.code, r.stderr)

		// It needs neither the server nor the lock.
		r = restore("--set", ids[1], "--list-files", "--sql-dsn", "u@"+closedAddress(t))
		assert.Equal(t, 0, r.code, r.stderr)
		assert.Equal(t, filepath.Join(stored, ids[0], "database.nbk.zst")+"\n"+
			filepath.Join(stored, ids[1], "database.nbk.gz")+"\n", r.stdout)

		r = restore("--set", "20000101-000000F")
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "20000101-000000F")

		// The full backup of the chain is damaged.
		damaged := filepath.Join(stored, ids[0], "database.nbk.zst")
		data, err := os.ReadFile(damaged)
		require.NoError(t, err)
		data[len(data)/2] ^= 0xff
		require.NoError(t, os.WriteFile(damaged, data, 0o600))
		target := folder + "restore-damaged.fdb"
		r = restore("--set", ids[1], "--target", target)
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "checksum")
		_, err = fb.Exec(t.Context(), "test", "!", "-e", target)
		assert.NoError(t, err, "a damaged backup must not reach the server")
	})
}

func TestRestoreByPath(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		env := settings(fb, "restore02", t.TempDir())
		file := createDatabase(t, fb, "RestorePath")
		addRow(t, fb, file)
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		r := fbvaultEnv(t, env, "backup", "--db", file)
		require.Equal(t, 0, r.code, r.stderr)
		target := strings.TrimSuffix(file, ".fdb") + "-restored.fdb"
		r = fbvaultEnv(t, env, "restore", "--db", file, "--target", target)
		require.Equal(t, 0, r.code, r.stderr)
		assertRows(t, fb, target, 1)
		cleanSpool(t, fb, "restore02")
	})
}

// A backup isn't in its own copy of the database: Firebird records it once it
// is complete. So a restored database that takes the place of the original may
// not have the full backup that the next differential one needs.
func TestBackupAfterRestore(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const database = "AfterRestore"
		repo := t.TempDir()
		env := settings(fb, "restore03", repo)
		file := createDatabase(t, fb, database)
		run := func(args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, append(args, "--db", database)...)
			cleanSpool(t, fb, "restore03")
			return r
		}
		succeed := func(args ...string) {
			t.Helper()
			r := run(args...)
			require.Equal(t, 0, r.code, r.stderr)
		}
		// replace puts a backup in the place of the database, and adds a row.
		replace := func(id string) {
			t.Helper()
			out, err := fb.Exec(t.Context(), "rm", file)
			require.NoError(t, err, out)
			succeed("restore", "--set", id)
			addRow(t, fb, database)
		}
		target := strings.TrimSuffix(file, ".fdb") + "-copy.fdb"
		// The latest backup has the rows of the database.
		check := func(rows int) {
			t.Helper()
			assertRows(t, fb, database, rows)
			succeed("restore", "--target", target)
			assertRows(t, fb, target, rows)
			out, err := fb.Exec(t.Context(), "rm", target)
			require.NoError(t, err, out)
		}
		folder := filepath.Join(repo, "backup", "restore03", database)
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		addRow(t, fb, database)
		succeed("backup", "--type", "full")
		addRow(t, fb, database)
		succeed("backup")
		ids := backups(t, folder)
		require.Len(t, ids, 2)

		// From the differential backup: its copy has the full one.
		replace(ids[1])
		succeed("backup")
		check(3)

		// From the first full backup: its copy has none.
		replace(ids[0])
		r := run("backup")
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "--type full")
		assert.Len(t, backups(t, folder), 3)
		succeed("backup", "--type", "full")
		check(2)
		addRow(t, fb, database)
		succeed("backup")
		check(3)

		// From a later full backup: its copy has the full one before it.
		addRow(t, fb, database)
		succeed("backup", "--type", "full")
		ids = backups(t, folder)
		require.Len(t, ids, 6)
		replace(ids[5])
		succeed("backup")
		check(5)
	})
}

// Without an agent, each command has only the lock of its own repository.
func TestTwoRepositories(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database, small = "tworepos01", "TwoReposLarge", "TwoReposSmall"
		createSharedDatabase(t, fb, database)
		addRow(t, fb, database)
		fill(t, fb, database)
		createSharedDatabase(t, fb, small)
		first, second := settings(fb, stanza, t.TempDir()), settings(fb, stanza, t.TempDir())
		for _, env := range [][]string{first, second} {
			require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		}
		r := fbvaultEnv(t, first, "backup", "--db", database)
		require.Equal(t, 0, r.code, r.stderr)

		inSpool := func() []string {
			files, err := filepath.Glob(filepath.Join(fb.SpoolLocalPath, "fbvault-"+stanza+"-*"))
			require.NoError(t, err)
			return files
		}
		// It stops while its file is in the spool folder.
		startRestore := func(target string) (*exec.Cmd, *log) {
			cmd := command(t, first, "restore", "--db", database, "--target", target)
			stderr := &log{}
			cmd.Stderr = stderr
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			require.Eventually(t, func() bool { return len(inSpool()) > 0 }, 30*time.Second, time.Millisecond, stderr)
			require.NoError(t, cmd.Process.Signal(syscall.SIGSTOP))
			return cmd, stderr
		}

		target := fb.DataPath + "/two-repositories.fdb"
		cmd, stderr := startRestore(target)
		files := inSpool()
		require.Len(t, files, 1, stderr)
		r = fbvaultEnv(t, second, "backup", "--db", small)
		require.Equal(t, 0, r.code, r.stderr)
		assert.Equal(t, files, inSpool(), "the file of the restore")
		require.NoError(t, cmd.Process.Signal(syscall.SIGCONT))
		_ = cmd.Wait()
		require.Equal(t, 0, cmd.ProcessState.ExitCode(), stderr)
		assertRows(t, fb, target, 1)
		cleanSpool(t, fb, stanza)

		cmd, _ = startRestore(fb.DataPath + "/two-repositories-killed.fdb")
		require.NoError(t, cmd.Process.Kill())
		_ = cmd.Wait()
		r = fbvaultEnv(t, second, "backup", "--db", small)
		require.Equal(t, 0, r.code, r.stderr)
		assert.Contains(t, r.stderr, "deleting a file left in the spool folder")
		cleanSpool(t, fb, stanza)
	})
}

func TestRestoreWithoutRoom(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "room01", "WithoutRoom"
		createSharedDatabase(t, fb, database)
		repo := t.TempDir()
		direct := settings(fb, stanza, repo)
		_, remoteEnv := remote(t, servedWithRestores(fb, stanza))
		require.Equal(t, 0, fbvaultEnv(t, direct, "stanza-create").code)
		r := fbvaultEnv(t, direct, "backup", "--db", database)
		require.Equal(t, 0, r.code, r.stderr)

		// The description says that the backup is larger than any disk.
		file := filepath.Join(repo, "backup", stanza, database, list(t, direct)[0].ID, "backup.json")
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		larger := regexp.MustCompile(`"size": \d+`).ReplaceAll(data, []byte(`"size": 1152921504606846976`))
		require.NotEqual(t, string(data), string(larger))
		require.NoError(t, os.WriteFile(file, larger, 0o600))

		target := fb.DataPath + "/without-room.fdb"
		for name, env := range map[string][]string{"direct": direct, "agent": remoteEnv(stanza, repo)} {
			r := fbvaultEnv(t, env, "restore", "--db", database, "--target", target)
			assert.Equal(t, 1, r.code, name)
			assert.Contains(t, r.stderr, "needs 1.0 EiB in the spool folder", name)
			assertNoFile(t, fb, target)
			cleanSpool(t, fb, stanza)
		}
	})
}
