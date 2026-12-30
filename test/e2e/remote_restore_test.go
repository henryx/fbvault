//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

func servedWithRestores(fb *services.Firebird, name string) string {
	return servedWithData(fb, name) + "allow-restore = true\n"
}

// assertNoFile checks that the server has no file at a path.
func assertNoFile(t *testing.T, fb *services.Firebird, path string) {
	t.Helper()
	out, err := fb.Exec(t.Context(), "test", "!", "-e", path)
	assert.NoError(t, err, "%s exists: %s", path, out)
}

func TestAgentRestore(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "remote05", "RemoteRestore"
		original := createSharedDatabase(t, fb, database)
		a, remoteEnv := remote(t, servedWithRestores(fb, stanza))
		repo := t.TempDir()
		env := remoteEnv(stanza, repo)
		run := func(code int, args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, code, r.code, r.stderr)
			cleanSpool(t, fb, stanza)
			return r
		}
		run(0, "stanza-create")
		for _, args := range [][]string{
			{"-Z", "zst", "backup", "--type", "full"}, {"-Z", "gz", "backup", "--type", "incr"}, {"-M", "logical", "backup"},
			{"-M", "archive", "-Z", "zst", "backup"}, {"backup", "--type", "incr"}, {"backup", "--type", "diff"},
		} {
			addRow(t, fb, database)
			run(0, append(args, "--db", database)...)
		}
		backups := list(t, env)
		require.Len(t, backups, 6)
		target := func(name string) string { return fb.DataPath + "/remote-restore-" + name + ".fdb" }
		for i, b := range backups {
			// How the data is sent doesn't depend on how it is stored.
			compress := []string{"none", "zst", "gz"}[i%3]
			r := run(0, "-Z", compress, "restore", "--db", database, "--set", b.ID, "--target", target(b.ID))
			assert.Empty(t, r.stdout)
			assertRows(t, fb, target(b.ID), i+1)
			assertLocked(t, fb, target(b.ID), false)
		}
		run(0, "restore", "--db", database, "--target", target("latest"))
		assertRows(t, fb, target("latest"), len(backups))
		assert.NotContains(t, a.log.String(), "level=WARN")

		// It never overwrites a database.
		addRow(t, fb, database)
		for _, b := range []listedBackup{backups[1], backups[2], backups[3]} {
			assert.Contains(t, run(1, "restore", "--db", database, "--set", b.ID).stderr, "exists", b.Mode)
		}
		assertRows(t, fb, database, len(backups)+1)
		// The default target is where the database was.
		out, err := fb.Exec(t.Context(), "rm", original)
		require.NoError(t, err, out)
		run(0, "restore", "--db", database)
		assertRows(t, fb, database, len(backups))

		// The incremental backup is damaged, but the full one arrives.
		stored := filepath.Join(repo, "backup", stanza, database, backups[1].ID, backups[1].File)
		data, err := os.ReadFile(stored)
		require.NoError(t, err)
		data[len(data)/2] ^= 0xff
		require.NoError(t, os.WriteFile(stored, data, 0o600))
		assert.Contains(t, run(1, "restore", "--db", database, "--set", backups[1].ID, "--target", target("damaged")).stderr, "checksum")
		assertNoFile(t, fb, target("damaged"))

		// Without allow-restore, nothing is sent and nothing is deleted.
		no, noEnv := remote(t, servedWithData(fb, stanza))
		r := fbvaultEnv(t, noEnv(stanza, repo), "restore", "--db", database, "--set", backups[0].ID, "--target", target("refused"))
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, noRestores)
		assert.NotContains(t, no.log.String(), "/spool/clean")
		assert.NotContains(t, no.log.String(), "/restore/receive")
		assert.Contains(t, no.log.String(), "level=WARN")
		assertNoFile(t, fb, target("refused"))
	})
}

// The backup is large enough to interrupt the transfer.
func TestAgentRestoreInterrupted(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "remote06", "RemoteRestoreBroken"
		createSharedDatabase(t, fb, database)
		fill(t, fb, database)
		a, remoteEnv := remote(t, servedWithRestores(fb, stanza))
		direct := remoteEnv(stanza, t.TempDir())
		require.Equal(t, 0, fbvaultEnv(t, direct, "stanza-create").code)
		for _, kind := range []string{"full", "incr"} {
			r := fbvaultEnv(t, direct, "backup", "--db", database, "--type", kind)
			require.Equal(t, 0, r.code, r.stderr)
		}
		target := fb.DataPath + "/remote-restore-broken.fdb"
		inSpool := func() []string {
			files, err := filepath.Glob(filepath.Join(fb.SpoolLocalPath, "fbvault-"+stanza+"-*"))
			require.NoError(t, err)
			return files
		}

		interrupt := func(do func(cmd *exec.Cmd, p *proxy)) {
			t.Helper()
			p := startProxy(t, "localhost:"+a.port)
			p.setSlow(true)
			cmd := command(t, append(direct, "FBVAULT_COMPRESS_TYPE=none", "FBVAULT_AGENT_PORT="+portOf(t, p.address)),
				"restore", "--db", database, "--target", target)
			stderr := &log{}
			cmd.Stderr = stderr
			require.NoError(t, cmd.Start())
			ended := make(chan struct{})
			// It ends when the command does: at the latest, killed by the cleanup.
			go func() { defer close(ended); _ = cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
			require.Eventually(t, func() bool {
				for _, file := range inSpool() {
					if info, err := os.Stat(file); err == nil && info.Size() > 0 {
						return true
					}
				}
				return false
			}, 30*time.Second, time.Millisecond, stderr)
			do(cmd, p)
			select {
			case <-ended:
			case <-time.After(2 * time.Minute): // a silent network: 30 seconds to notice it, 30 to try again
				_ = cmd.Process.Signal(syscall.SIGQUIT) // it prints its goroutines
				<-ended
				t.Fatalf("the command still runs: %s\nagent: %s", stderr, a.log)
			}
			require.NotEqual(t, 0, cmd.ProcessState.ExitCode(), "it ended before the interruption")
			assertNoFile(t, fb, target)
		}
		for name, do := range map[string]func(cmd *exec.Cmd, p *proxy){
			"interrupted": func(cmd *exec.Cmd, _ *proxy) { require.NoError(t, cmd.Process.Signal(syscall.SIGINT)) },
			"killed":      func(cmd *exec.Cmd, _ *proxy) { require.NoError(t, cmd.Process.Kill()) },
			"cancelled": func(*exec.Cmd, *proxy) {
				r := fbvaultEnv(t, direct, "cancel")
				assert.Equal(t, 0, r.code, r.stderr)
			},
			"connection lost": func(_ *exec.Cmd, p *proxy) { p.reset(0, 0) },
			"network silent": func(_ *exec.Cmd, p *proxy) {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.silent = true
			},
		} {
			t.Log(name)
			interrupt(do)
			require.Eventually(t, func() bool { return len(inSpool()) == 0 }, time.Minute, 100*time.Millisecond, name)
		}
		// The agent ends only when it has cleaned.
		interrupt(func(*exec.Cmd, *proxy) { require.NoError(t, a.cmd.Process.Signal(syscall.SIGTERM)) })
		<-a.ended
		assert.Equal(t, 0, a.cmd.ProcessState.ExitCode(), a.log)
		assert.Empty(t, inSpool())
		a.start(t)
		// Killed, it can't: the next restore does.
		interrupt(func(*exec.Cmd, *proxy) { require.NoError(t, a.cmd.Process.Kill()) })
		<-a.ended
		assert.NotEmpty(t, inSpool())
		a.start(t)
		r := fbvaultEnv(t, direct, "restore", "--db", database, "--target", target)
		require.Equal(t, 0, r.code, r.stderr)
		assert.Empty(t, inSpool())
		assertRows(t, fb, target, 0)
	})
}

// Two repositories have locks of their own, so their commands can use a stanza
// of an agent at the same time.
func TestAgentTwoRepositories(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database, small = "remote07", "RemoteTwoLarge", "RemoteTwoSmall"
		createSharedDatabase(t, fb, database)
		addRow(t, fb, database)
		fill(t, fb, database)
		createSharedDatabase(t, fb, small)
		a, remoteEnv := remote(t, servedWithRestores(fb, stanza))
		first, second := remoteEnv(stanza, t.TempDir()), remoteEnv(stanza, t.TempDir())
		for _, env := range [][]string{first, second} {
			require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		}
		r := fbvaultEnv(t, first, "backup", "--db", database)
		require.Equal(t, 0, r.code, r.stderr)

		p := startProxy(t, "localhost:"+a.port)
		p.setSlow(true)
		target := fb.DataPath + "/remote-two.fdb"
		cmd := command(t, append(first, "FBVAULT_COMPRESS_TYPE=none", "FBVAULT_AGENT_PORT="+portOf(t, p.address)),
			"restore", "--db", database, "--target", target)
		stderr := &log{}
		cmd.Stderr = stderr
		require.NoError(t, cmd.Start())
		ended := make(chan struct{})
		// It ends when the command does: at the latest, killed by the cleanup.
		go func() { defer close(ended); _ = cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
		inSpool := func() []string {
			files, err := filepath.Glob(filepath.Join(fb.SpoolLocalPath, "fbvault-"+stanza+"-*"))
			require.NoError(t, err)
			return files
		}
		require.Eventually(t, func() bool { return len(inSpool()) > 0 }, 30*time.Second, time.Millisecond, stderr)

		r = fbvaultEnv(t, second, "backup", "--db", small)
		require.Equal(t, 0, r.code, r.stderr)
		select {
		case <-ended:
			t.Fatalf("the restore ended before the backup: %s", stderr)
		default:
		}
		assert.Len(t, inSpool(), 1, "the file of the restore")
		p.setSlow(false)
		select {
		case <-ended:
		case <-time.After(2 * time.Minute):
			t.Fatalf("the restore still runs: %s", stderr)
		}
		require.Equal(t, 0, cmd.ProcessState.ExitCode(), stderr)
		assertRows(t, fb, target, 1)
		cleanSpool(t, fb, stanza)
	})
}
