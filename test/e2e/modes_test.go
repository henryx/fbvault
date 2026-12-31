//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// createSharedDatabase creates a database whose file the tests can read, and
// returns its path on the server.
func createSharedDatabase(t *testing.T, fb *services.Firebird, alias string) string {
	t.Helper()
	file, err := fb.CreateSharedDatabase(t.Context(), alias)
	require.NoError(t, err)
	return file
}

func withData(fb *services.Firebird, env []string) []string {
	return append(env, "FBVAULT_DATA_PATH="+fb.DataPath, "FBVAULT_DATA_LOCAL_PATH="+fb.DataLocalPath)
}

// assertLocked checks whether a database is locked for a copy of its file.
func assertLocked(t *testing.T, fb *services.Firebird, database string, want bool) {
	t.Helper()
	out, err := fb.SQL(t.Context(), database, "set heading off; select 'state=' || mon$backup_state from mon$database;")
	require.NoError(t, err)
	state := "state=0"
	if want {
		state = "state=1"
	}
	assert.Contains(t, out, state)
}

type listedBackup struct {
	ID, Mode, Type, GUID, File string
	BasedOn                    string `json:"based-on"`
}

func list(t *testing.T, env []string) []listedBackup {
	t.Helper()
	r := fbvaultEnv(t, env, "list", "-o", "json")
	require.Equal(t, 0, r.code, r.stderr)
	var backups []listedBackup
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &backups))
	return backups
}

func TestModes(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "modes01", "Modes"
		repo := t.TempDir()
		env := withData(fb, settings(fb, stanza, repo))
		run := func(args ...string) {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, 0, r.code, r.stderr)
			cleanSpool(t, fb, stanza)
		}
		file := createSharedDatabase(t, fb, database)
		run("stanza-create")

		// The other modes don't disturb the chain of the physical backups.
		steps := []struct{ mode, kind string }{
			{"logical", ""}, {"physical", "full"}, {"archive", ""}, {"physical", "incr"},
			{"logical", ""}, {"archive", ""}, {"physical", "incr"}, {"physical", "diff"},
		}
		for _, step := range steps {
			addRow(t, fb, database)
			args := []string{"--mode", step.mode, "backup", "--db", database}
			if step.kind != "" {
				args = append(args, "--type", step.kind)
			}
			run(args...)
			assertLocked(t, fb, database, false)
		}
		backups := list(t, env)
		require.Len(t, backups, len(steps))
		for i, b := range backups {
			step := steps[i]
			assert.Equal(t, step.mode, b.Mode)
			suffix := map[string]string{"logical": "L", "archive": "A", "full": "F", "incr": "I", "diff": "D"}
			if step.kind == "" {
				assert.Equal(t, "full", b.Type)
				assert.Regexp(t, `^\d{8}-\d{6}`+suffix[step.mode]+"$", b.ID)
				assert.Empty(t, b.BasedOn)
			} else {
				assert.Equal(t, step.kind, b.Type)
				assert.True(t, strings.HasSuffix(b.ID, suffix[step.kind]), b.ID)
			}
			assert.Equal(t, step.mode == "logical", b.GUID == "", b.ID)
		}
		assert.Equal(t, backups[1].ID, backups[3].BasedOn)
		assert.Equal(t, backups[3].ID, backups[6].BasedOn)
		assert.Equal(t, backups[1].ID, backups[7].BasedOn)

		base := strings.TrimSuffix(file, ".fdb")
		for i, b := range backups {
			target := base + "-" + b.ID + ".fdb"
			run("restore", "--db", database, "--set", b.ID, "--target", target)
			assertRows(t, fb, target, i+1)
			assertLocked(t, fb, target, false)
		}
		// Neither overwrites a database.
		for _, i := range []int{0, 2} {
			r := fbvaultEnv(t, env, "restore", "--db", database, "--set", backups[i].ID, "--target", file)
			assert.Equal(t, 1, r.code)
			cleanSpool(t, fb, stanza)
		}
		assertRows(t, fb, database, len(steps))

		// Each mode has its own count.
		run("--repo-retention-full", "1", "expire")
		left := []string{}
		for _, b := range list(t, env) {
			left = append(left, b.ID)
		}
		assert.Equal(t, []string{backups[1].ID, backups[3].ID, backups[4].ID, backups[5].ID, backups[6].ID, backups[7].ID}, left)

		for _, mode := range []string{"logical", "archive"} {
			r := fbvaultEnv(t, env, "--mode", mode, "backup", "--db", "NoSuchDatabase")
			assert.Equal(t, 1, r.code, mode)
		}
		assert.Len(t, list(t, env), len(left))
	})
}

func TestModeUsage(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"logical", "archive"} {
		r := fbvault(t, "-N", "fb01", "-D", "u@h", "-P", "/spool", "--mode", mode, "backup", "--db", "Sales", "--type", "diff")
		assert.Equal(t, 2, r.code)
		assert.Contains(t, r.stderr, "--type")
	}
	r := fbvault(t, "-N", "fb01", "-D", "u@h", "-P", "/spool", "--mode", "archive", "--data-local-path", "/d", "backup", "--db", "Sales")
	assert.Equal(t, 2, r.code)
	assert.Contains(t, r.stderr, "data-path")
}

func TestArchiveProblems(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "archive01", "Archive"
		repo := t.TempDir()
		plain := append(settings(fb, stanza, repo), "FBVAULT_MODE=archive")
		env := withData(fb, plain)
		file := createSharedDatabase(t, fb, database)
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		backup := func(env []string, want string, args ...string) {
			t.Helper()
			r := fbvaultEnv(t, env, append(args, "backup", "--db", database)...)
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, want)
			assert.Empty(t, list(t, env))
		}

		// FBVault doesn't see the file.
		backup(plain, "data-path")
		backup(env, "data-path", "--data-path", "/another/folder")
		backup(env, "data-local-path", "--data-local-path", t.TempDir())
		assertLocked(t, fb, database, false)
		// It sees another one.
		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, database+".fdb"), make([]byte, 8192), 0o600))
		backup(env, "data-local-path", "--data-local-path", other)
		assertLocked(t, fb, database, false)

		// Someone else locked it.
		_, err := fb.SQL(t.Context(), database, "alter database begin backup; commit;")
		require.NoError(t, err)
		backup(env, "locked")
		assertLocked(t, fb, database, true)
		_, err = fb.SQL(t.Context(), database, "alter database end backup; commit;")
		require.NoError(t, err)

		_, err = fb.SQL(t.Context(), database, "alter database add file '"+file+"2' starting at page 1000; commit;")
		require.NoError(t, err)
		backup(env, "more than one file")
		assertLocked(t, fb, database, false)
	})
}

// fill makes a database large, with data that doesn't compress much.
func fill(t *testing.T, fb *services.Firebird, database string) {
	t.Helper()
	_, err := fb.SQL(t.Context(), database, `create table big (s varchar(2000) character set octets); commit;
set term ^; execute block as declare i int = 0; declare s varchar(2000) character set octets; begin
while (i < 60) do begin s = coalesce(s, '') || gen_uuid(); i = i + 1; end
i = 0; while (i < 60000) do begin insert into big values (gen_uuid() || :s); i = i + 1; end end^
set term ;^ commit;`)
	require.NoError(t, err)
}

// The database is large enough to stop FBVault while it copies the file.
func TestArchiveInterrupted(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "archive02", "Interrupted"
		repo := t.TempDir()
		env := append(withData(fb, settings(fb, stanza, repo)), "FBVAULT_MODE=archive")
		createSharedDatabase(t, fb, database)
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		fill(t, fb, database)

		// interrupt starts a backup and sends a signal during the copy.
		interrupt := func(signal syscall.Signal) {
			t.Helper()
			cmd := command(t, append(env, "FBVAULT_COMPRESS_TYPE=gz"), "backup", "--db", database)
			require.NoError(t, cmd.Start())
			copying := filepath.Join(repo, "backup", stanza, database, ".new", "database.fdb.gz")
			require.Eventually(t, func() bool {
				info, err := os.Stat(copying)
				return err == nil && info.Size() > 0
			}, 20*time.Second, time.Millisecond)
			require.NoError(t, cmd.Process.Signal(signal))
			_ = cmd.Wait()
			require.NotEqual(t, 0, cmd.ProcessState.ExitCode(), "it ended before the signal")
		}

		interrupt(syscall.SIGTERM)
		assertLocked(t, fb, database, false)
		assert.Empty(t, list(t, env))

		// Killed, it can't unlock the database: the next backup, of any mode, does.
		for _, mode := range []string{"physical", "archive"} {
			interrupt(syscall.SIGKILL)
			assertLocked(t, fb, database, true)
			addRow(t, fb, database)
			r := fbvaultEnv(t, env, "--mode", mode, "backup", "--db", database)
			require.Equal(t, 0, r.code, r.stderr)
			assert.Contains(t, r.stderr, "level=WARN")
			assertLocked(t, fb, database, false)
		}
		r := fbvaultEnv(t, env, "restore", "--db", database, "--target", fb.DataPath+"/interrupted-restored.fdb")
		require.Equal(t, 0, r.code, r.stderr)
		assertRows(t, fb, fb.DataPath+"/interrupted-restored.fdb", 2)

		// Someone unlocked it, and someone else locked it again.
		interrupt(syscall.SIGKILL)
		_, err := fb.SQL(t.Context(), database, "alter database end backup; commit; alter database begin backup; commit;")
		require.NoError(t, err)
		r = fbvaultEnv(t, env, "backup", "--db", database)
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "locked")
		assertLocked(t, fb, database, true)
		_, err = fb.SQL(t.Context(), database, "alter database end backup; commit;")
		require.NoError(t, err)
		assert.Equal(t, 0, fbvaultEnv(t, env, "backup", "--db", database).code)
	})
}

// Someone else unlocks the database while FBVault copies its file, which then
// changes: the copy is not good.
func TestArchiveUnlocked(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "archive03", "Unlocked"
		createSharedDatabase(t, fb, database)
		fill(t, fb, database)
		_, remoteEnv := remote(t, servedWithData(fb, stanza))
		repo := t.TempDir()
		local := withData(fb, settings(fb, stanza, repo))
		require.Equal(t, 0, fbvaultEnv(t, local, "stanza-create").code)

		for name, env := range map[string][]string{"local": local, "agent": remoteEnv(stanza, repo)} {
			env = append(env, "FBVAULT_MODE=archive", "FBVAULT_COMPRESS_TYPE=gz")
			for _, relock := range []bool{false, true} {
				t.Logf("%s, locked again: %t", name, relock)
				cmd := command(t, env, "backup", "--db", database)
				stderr := &log{}
				cmd.Stderr = stderr
				require.NoError(t, cmd.Start())
				t.Cleanup(func() { _ = cmd.Process.Kill() }) // also if it is stopped
				copying := filepath.Join(repo, "backup", stanza, database, ".new", "database.fdb.gz")
				assert.Eventually(t, func() bool {
					info, err := os.Stat(copying)
					return err == nil && info.Size() > 0
				}, 20*time.Second, time.Millisecond)
				// Otherwise the copy may end first, if the unlock is slow. The data of
				// an agent waits too: it is more than the connection holds.
				require.NoError(t, cmd.Process.Signal(syscall.SIGSTOP))
				statements := "alter database end backup; commit;"
				if relock {
					statements += " alter database begin backup; commit;"
				}
				_, err := fb.SQL(t.Context(), database, statements)
				require.NoError(t, err)
				_, err = os.Stat(copying)
				require.NoError(t, err, "the copy ended before the unlock")
				require.NoError(t, cmd.Process.Signal(syscall.SIGCONT))
				_ = cmd.Wait()

				assert.Equal(t, 1, cmd.ProcessState.ExitCode(), stderr)
				assert.Contains(t, stderr.String(), "not by FBVault")
				assert.NotContains(t, stderr.String(), "may still be locked")
				assert.Empty(t, list(t, local))
				// The agent ends its lock when the command ends.
				time.Sleep(time.Second)
				assertLocked(t, fb, database, relock)
				if relock {
					_, err = fb.SQL(t.Context(), database, "alter database end backup; commit;")
					require.NoError(t, err)
				}
			}
		}
		r := fbvaultEnv(t, local, "--mode", "archive", "backup", "--db", database)
		require.Equal(t, 0, r.code, r.stderr)
		assert.NotContains(t, r.stderr, "level=WARN", "nothing is left to unlock")
	})
}
