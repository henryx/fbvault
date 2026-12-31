//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

func TestStanzaUnlock(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	args := []string{"-P", t.TempDir(), "-R", repo}
	unlock := func(flags ...string) result {
		t.Helper()
		command := append([]string{"-N", "fb01", "-D", "u@" + closedAddress(t)}, args...)
		return fbvault(t, append(append(command, "stanza-unlock"), flags...)...)
	}
	state := func() string {
		t.Helper()
		r := fbvault(t, append(append([]string{"-N", "fb01", "-D", "u@h"}, args...), "status", "-o", "json")...)
		return parseStatus(t, r)[0].State
	}
	r := unlock()
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "stanza-create")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "backup", "fb01"), 0o750))
	for _, flags := range [][]string{nil, {"--force"}} {
		r = unlock(flags...)
		assert.Equal(t, 0, r.code, r.stderr)
		assert.Empty(t, r.stdout)
	}

	host, err := os.Hostname()
	require.NoError(t, err)
	backup := append(args[:len(args):len(args)], "backup", "--db", "Sales")
	for _, tt := range []struct {
		name  string
		stuck bool // it doesn't react to SIGTERM
		flags []string
		least time.Duration
		state string
	}{
		{"it cleans up", false, []string{"--force"}, 0, "cancelled"},
		{"stuck", true, []string{"-f", "-t", "1s"}, time.Second, "interrupted"},
		{"at once", false, []string{"--force", "--timeout", "0"}, 0, "interrupted"},
	} {
		cmd := startHanging(t, backup)
		if tt.stuck {
			require.NoError(t, cmd.Process.Signal(syscall.SIGSTOP))
		}
		r := unlock()
		assert.Equal(t, 1, r.code, tt.name)
		for _, want := range []string{"backup", host, strconv.Itoa(cmd.Process.Pid), "--force"} {
			assert.Contains(t, r.stderr, want, tt.name)
		}
		assert.Equal(t, "running", state(), tt.name)

		start := time.Now()
		r = unlock(tt.flags...)
		require.Equal(t, 0, r.code, r.stderr)
		assert.GreaterOrEqual(t, time.Since(start), tt.least, tt.name)
		assert.Less(t, time.Since(start), 10*time.Second, tt.name)
		_ = cmd.Wait()
		assert.Equal(t, tt.state, state(), tt.name)
	}
}

func TestStanzaUnlockUsage(t *testing.T) {
	t.Parallel()
	for _, flags := range [][]string{{"--timeout", "10s"}, {"--force", "--timeout", "45"}, {"--force", "--timeout=-1s"}} {
		r := fbvault(t, append([]string{"-N", "fb01", "-D", "u@h", "-P", "/spool", "-R", t.TempDir(), "stanza-unlock"}, flags...)...)
		assert.Equal(t, 2, r.code, flags)
		assert.Contains(t, r.stderr, "--timeout", flags)
	}
}

// The backup can't unlock the database, since its server is silent.
func TestStanzaUnlockDatabase(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const database = "UnlockStanza"
		createSharedDatabase(t, fb, database)
		p := startProxy(t, fb.Address)
		env := append(withData(fb, settings(fb, "unlock01", t.TempDir())), "FBVAULT_MODE=archive")
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		const unlock = 3 // its connection, see TestSilentServer
		p.reset(unlock, 1)
		cmd := command(t, append(env, "FBVAULT_SQL_DSN="+fb.User+"@"+p.address), "backup", "--db", database)
		require.NoError(t, cmd.Start())
		ended := make(chan struct{})
		// It ends when the command does: at the latest, killed by the cleanup.
		go func() { defer close(ended); _ = cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
		require.Eventually(t, p.isSilent, 30*time.Second, 10*time.Millisecond)
		assertLocked(t, fb, database, true)

		r := fbvaultEnv(t, env, "stanza-unlock", "--force", "--timeout", "1s")
		require.Equal(t, 0, r.code, r.stderr)
		assert.Contains(t, r.stderr, database)
		assertLocked(t, fb, database, false)
		r = fbvaultEnv(t, env, "backup", "--db", database)
		require.Equal(t, 0, r.code, r.stderr)
		assert.NotContains(t, r.stderr, "level=WARN", "nothing is left to unlock")
	})
}
