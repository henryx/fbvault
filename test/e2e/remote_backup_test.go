//go:build e2e

package e2e

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

func servedWithData(fb *services.Firebird, name string) string {
	return served(name, fb.DSN(), fb.Password, fb.SpoolPath, fb.SpoolLocalPath) +
		"data-path = \"" + fb.DataPath + "\"\ndata-local-path = \"" + fb.DataLocalPath + "\"\n"
}

func TestAgentBackup(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "remote02", "RemoteBackup"
		file := createSharedDatabase(t, fb, database)
		a, remoteEnv := remote(t, servedWithData(fb, stanza))
		repo := t.TempDir()
		env, local := remoteEnv(stanza, repo), settings(fb, stanza, repo)
		run := func(env []string, args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, 0, r.code, r.stderr)
			cleanSpool(t, fb, stanza)
			return r
		}
		run(env, "stanza-create")

		steps := []struct{ mode, kind, compress string }{
			{"physical", "full", "zst"}, {"logical", "", "gz"}, {"archive", "", "zst"}, {"physical", "incr", "none"},
			{"physical", "diff", "gz"}, {"archive", "", "none"},
		}
		for _, step := range steps {
			addRow(t, fb, database)
			args := []string{"-M", step.mode, "-Z", step.compress, "backup", "--db", database}
			if step.kind != "" {
				args = append(args, "--type", step.kind)
			}
			run(env, args...)
			assertLocked(t, fb, database, false)
		}
		// One without the agent continues the chain, and the reverse.
		addRow(t, fb, database)
		run(local, "backup", "--db", database, "--type", "incr")
		addRow(t, fb, database)
		run(env, "backup", "--db", database, "--type", "incr")
		assert.NotContains(t, a.log.String(), "level=WARN")

		run(local, "verify")
		backups := list(t, local)
		require.Len(t, backups, len(steps)+2)
		for i, b := range backups {
			if i < len(steps) {
				assert.Equal(t, steps[i].mode, b.Mode)
			}
			target := fb.DataPath + "/remote-" + b.ID + ".fdb"
			run(local, "restore", "--db", database, "--set", b.ID, "--target", target)
			assertRows(t, fb, target, i+1)
		}

		// The errors are those of a backup without an agent.
		refused := func(want string, args ...string) {
			t.Helper()
			r := fbvaultEnv(t, env, append(args, "backup", "--db", database)...)
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, want)
			assert.Len(t, list(t, local), len(backups))
			cleanSpool(t, fb, stanza)
		}
		out, err := fb.Exec(t.Context(), "fbsvcmgr", "localhost:service_mgr", "user", fb.User, "password", fb.Password,
			"action_nbak", "dbname", database, "nbk_file", "/tmp/remote-outside.nbk", "nbk_level", "0")
		require.NoError(t, err, out)
		refused("--type full")
		_, err = fb.SQL(t.Context(), database, "alter database begin backup; commit;")
		require.NoError(t, err)
		refused("not by FBVault", "-M", "archive")
		assertLocked(t, fb, database, true)
		_, err = fb.SQL(t.Context(), database, "alter database end backup; commit;")
		require.NoError(t, err)
		_, err = fb.SQL(t.Context(), database, "alter database add file '"+file+"2' starting at page 1000; commit;")
		require.NoError(t, err)
		refused("more than one file", "-M", "archive")
		assertLocked(t, fb, database, false)
		// A killed agent left a file, which the next backup deletes.
		require.NoError(t, os.WriteFile(filepath.Join(fb.SpoolLocalPath, "fbvault-"+stanza+"-LEFT.nbk"), nil, 0o600))
		refused("more than one file", "-M", "archive")
	})
}

func (p *proxy) setSlow(slow bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slow = slow
}

func portOf(t *testing.T, address string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	return port
}

func TestAgentBackupInterrupted(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		for _, mode := range []string{"archive", "physical"} {
			// A silent network is a test of its own: it waits for a minute.
			for name, silent := range map[string]bool{mode: false, mode + "Silent": true} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					testAgentBackupInterrupted(t, fb, mode, "remote04"+name, "RemoteBroken"+name, silent)
				})
			}
		}
	})
}

// testAgentBackupInterrupted interrupts backups of a mode, only with a silent
// network or in all the other ways. The database is large enough to interrupt
// the transfer.
func testAgentBackupInterrupted(t *testing.T, fb *services.Firebird, mode, stanza, database string, silent bool) {
	createSharedDatabase(t, fb, database)
	fill(t, fb, database)
	a, remoteEnv := remote(t, servedWithData(fb, stanza))
	repo := t.TempDir()
	direct := remoteEnv(stanza, repo)
	require.Equal(t, 0, fbvaultEnv(t, direct, "stanza-create").code)

	// interrupt starts a backup and calls do during the transfer.
	interrupt := func(do func(cmd *exec.Cmd, p *proxy)) {
		t.Helper()
		p := startProxy(t, "localhost:"+a.port)
		p.setSlow(true)
		// A killed command leaves it: it would look as if this one had started.
		require.NoError(t, os.RemoveAll(filepath.Join(repo, "backup", stanza, database, ".new")))
		env := append(direct, "FBVAULT_COMPRESS_TYPE=none", "FBVAULT_MODE="+mode, "FBVAULT_AGENT_ADDRESS=localhost", "FBVAULT_AGENT_PORT="+portOf(t, p.address))
		cmd := command(t, env, "backup", "--db", database)
		stderr := &log{}
		cmd.Stderr = stderr
		require.NoError(t, cmd.Start())
		ended := make(chan struct{})
		// It ends when the command does: at the latest, killed by the cleanup.
		go func() { defer close(ended); _ = cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
		require.Eventually(t, func() bool {
			files, err := filepath.Glob(filepath.Join(repo, "backup", stanza, database, ".new", "database.*"))
			if err != nil || len(files) == 0 {
				return false
			}
			info, err := os.Stat(files[0])
			return err == nil && info.Size() > 0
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
		assert.Empty(t, list(t, direct))
		assert.NotContains(t, stderr.String()+a.log.String(), fb.Password)
	}
	// clean waits until the agent has unlocked the database and deleted its files.
	clean := func(name string) {
		t.Helper()
		require.Eventually(t, func() bool {
			left, err := filepath.Glob(filepath.Join(fb.SpoolLocalPath, "fbvault-"+stanza+"-*"))
			return err == nil && len(left) == 0
		}, time.Minute, 100*time.Millisecond, name)
		require.Eventually(t, func() bool {
			out, err := fb.SQL(t.Context(), database, "set heading off; select 'state=' || mon$backup_state from mon$database;")
			return err == nil && strings.Contains(out, "state=0")
		}, time.Minute, 100*time.Millisecond, name)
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
		"disk not writable": func(_ *exec.Cmd, p *proxy) {
			p.setSlow(false)
			// The data goes on, but the backup can't be completed.
			folder := filepath.Join(repo, "backup", stanza, database)
			require.NoError(t, os.Chmod(filepath.Join(folder, ".new"), 0o500)) //nolint:gosec // a folder
		},
	} {
		if silent != (name == "network silent") {
			continue
		}
		if name == "disk not writable" && os.Getuid() == 0 {
			continue
		}
		t.Logf("%s %s", mode, name)
		interrupt(do)
		clean(mode + " " + name)
		_ = os.Chmod(filepath.Join(repo, "backup", stanza, database, ".new"), 0o750) //nolint:gosec // a folder
	}
	if silent {
		return
	}
	// The agent ends only when it has cleaned.
	interrupt(func(*exec.Cmd, *proxy) { require.NoError(t, a.cmd.Process.Signal(syscall.SIGTERM)) })
	<-a.ended
	assert.Equal(t, 0, a.cmd.ProcessState.ExitCode(), a.log)
	assertLocked(t, fb, database, false)
	cleanSpool(t, fb, stanza)
	a.start(t)

	// Killed, it can't: the next command does.
	interrupt(func(*exec.Cmd, *proxy) { require.NoError(t, a.cmd.Process.Kill()) })
	<-a.ended
	assertLocked(t, fb, database, mode == "archive")
	a.start(t)
	if mode == "archive" {
		r := fbvaultEnv(t, direct, "stanza-unlock")
		require.Equal(t, 0, r.code, r.stderr)
		assert.Contains(t, r.stderr, database)
		assertLocked(t, fb, database, false)
		interrupt(func(*exec.Cmd, *proxy) { require.NoError(t, a.cmd.Process.Kill()) })
		<-a.ended
		a.start(t)
	}
	r := fbvaultEnv(t, direct, "-M", "archive", "backup", "--db", database)
	require.Equal(t, 0, r.code, r.stderr)
	assertLocked(t, fb, database, false)
	cleanSpool(t, fb, stanza)
	require.Equal(t, 0, fbvaultEnv(t, direct, "verify").code)
}

// The backup is stored, but the record of its job can't be written. The slow
// transfer gives the time to take away the permission.
func TestBackupWithoutRecord(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "remote08", "RemoteRecord"
		createSharedDatabase(t, fb, database)
		fill(t, fb, database)
		a, remoteEnv := remote(t, servedWithData(fb, stanza))
		repo := t.TempDir()
		env := append(remoteEnv(stanza, repo), "FBVAULT_REPO_RETENTION_FULL=1", "FBVAULT_REPO_EXPIRE_AUTO=true")
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		r := fbvaultEnv(t, env, "backup", "--db", database, "--type", "full")
		require.Equal(t, 0, r.code, r.stderr)
		old := list(t, env)[0].ID

		p := startProxy(t, "localhost:"+a.port)
		p.setSlow(true)
		cmd := command(t, append(env, "FBVAULT_AGENT_PORT="+portOf(t, p.address)), "backup", "--db", database, "--type", "full")
		stderr := &log{}
		cmd.Stderr = stderr
		require.NoError(t, cmd.Start())
		ended := make(chan struct{})
		// It ends when the command does: at the latest, killed by the cleanup.
		go func() { defer close(ended); _ = cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
		require.Eventually(t, func() bool {
			info, err := os.Stat(filepath.Join(repo, "backup", stanza, database, ".new", "database.nbk"))
			return err == nil && info.Size() > 0
		}, 30*time.Second, time.Millisecond, stderr)
		jobs := filepath.Join(repo, "job", stanza)
		t.Cleanup(func() { _ = os.Chmod(jobs, 0o700) }) //nolint:gosec // a folder
		require.NoError(t, os.Chmod(jobs, 0o500))       //nolint:gosec // a folder
		p.setSlow(false)
		select {
		case <-ended:
		case <-time.After(2 * time.Minute):
			t.Fatalf("the command still runs: %s", stderr)
		}
		assert.Equal(t, 0, cmd.ProcessState.ExitCode(), stderr)
		assert.Contains(t, stderr.String(), "level=WARN")
		backups := list(t, env)
		require.Len(t, backups, 1, "the old one expires")
		assert.NotEqual(t, old, backups[0].ID)
	})
}
