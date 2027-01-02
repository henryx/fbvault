//go:build e2e

package e2e

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// settings returns the variables of a stanza on a server.
func settings(fb *services.Firebird, stanza, repo string) []string {
	return []string{
		"FBVAULT_STANZA=" + stanza,
		"FBVAULT_SQL_DSN=" + fb.DSN(),
		"FBVAULT_SQL_PASSWORD=" + fb.Password,
		"FBVAULT_SPOOL_PATH=" + fb.SpoolPath,
		"FBVAULT_SPOOL_LOCAL_PATH=" + fb.SpoolLocalPath,
		"FBVAULT_REPO_PATH=" + repo,
	}
}

// cleanSpool checks that a stanza left no file in the spool folder, which the
// tests share: each uses stanzas of its own.
func cleanSpool(t *testing.T, fb *services.Firebird, stanza string) {
	t.Helper()
	for _, pattern := range []string{"fbvault-" + stanza + "-*", ".fbvault-" + stanza + "-*"} {
		left, err := filepath.Glob(filepath.Join(fb.SpoolLocalPath, pattern))
		require.NoError(t, err)
		assert.Empty(t, left, "files left in the spool folder")
	}
}

func TestStanzaCreate(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		repo := filepath.Join(t.TempDir(), "repo")
		env := func(replace ...string) []string {
			return append(settings(fb, "create01", repo), replace...)
		}
		backup := filepath.Join(repo, "backup", "create01", "a-backup")

		// The steps depend on each other.
		r := fbvaultEnv(t, env(), "stanza-create")
		require.Equal(t, 0, r.code, r.stderr)
		assert.Empty(t, r.stdout)
		assert.DirExists(t, filepath.Dir(backup))
		cleanSpool(t, fb, "create01")

		require.NoError(t, os.WriteFile(backup, []byte("data"), 0o600))
		r = fbvaultEnv(t, env(), "stanza-create")
		require.Equal(t, 0, r.code, r.stderr)
		assert.FileExists(t, backup, "running it again keeps the backups")

		r = fbvaultEnv(t, env("FBVAULT_STANZA=create02"), "stanza-create")
		require.Equal(t, 0, r.code, r.stderr)
		assert.DirExists(t, filepath.Join(repo, "backup", "create02"))
		assert.FileExists(t, backup, "stanzas share the repository")

		failures := []struct{ name, replace, want string }{
			{"wrong password", "FBVAULT_SQL_PASSWORD=wr0ng", "password"},
			{"spool-path missing on the server", "FBVAULT_SPOOL_PATH=/nosuch", "spool-path"},
			{"spool-local-path missing", "FBVAULT_SPOOL_LOCAL_PATH=/nosuch", "spool-local-path"},
			{"different folders", "FBVAULT_SPOOL_LOCAL_PATH=" + t.TempDir(), "spool-path"},
		}
		for _, tt := range failures {
			t.Run(tt.name, func(t *testing.T) {
				r := fbvaultEnv(t, env("FBVAULT_STANZA=create03", tt.replace), "stanza-create")
				assert.Equal(t, 1, r.code)
				assert.Contains(t, r.stderr, tt.want)
				assert.NotContains(t, r.stderr, "wr0ng")
				assert.NotContains(t, r.stderr, fb.Password)
				assert.NoDirExists(t, filepath.Join(repo, "backup", "create03"))
				cleanSpool(t, fb, "create03")
			})
		}
	})
}

// Firebird creates its files with the mode 0660: without a default ACL, a user
// other than its own can't read them.
func TestStanzaCreateWithoutACL(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every file")
	}
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		spool, err := os.MkdirTemp(fb.SpoolLocalPath, "no-acl-")
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, os.RemoveAll(spool)) })
		out, err := exec.CommandContext(t.Context(), "setfacl", "-b", spool).CombinedOutput()
		require.NoError(t, err, string(out))
		require.NoError(t, os.Chmod(spool, 0o777)) //nolint:gosec // the server is another user

		repo := t.TempDir()
		env := append(settings(fb, "noacl", repo),
			"FBVAULT_SPOOL_PATH="+fb.SpoolPath+"/"+filepath.Base(spool), "FBVAULT_SPOOL_LOCAL_PATH="+spool)
		r := fbvaultEnv(t, env, "stanza-create")
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "permission denied")
		assert.Contains(t, r.stderr, "setfacl -m u:"+strconv.Itoa(os.Getuid())+":rwx")
		assert.Contains(t, r.stderr, spool)
		assert.NoDirExists(t, filepath.Join(repo, "backup", "noacl"))
		left, err := os.ReadDir(spool)
		require.NoError(t, err)
		assert.Empty(t, left)
	})
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return listener
}

// silentServer listens as a server that never answers, so a command that
// connects to it holds its lock. connected receives each connection.
func silentServer(t *testing.T) (address string, connected <-chan net.Conn) {
	t.Helper()
	listener := listen(t)
	conns := make(chan net.Conn, 10)
	done := make(chan struct{})
	// It ends when the cleanup closes the listener.
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns <- conn
		}
	}()
	t.Cleanup(func() {
		assert.NoError(t, listener.Close())
		<-done
	})
	return listener.Addr().String(), conns
}

// closedAddress returns an address where nothing listens.
func closedAddress(t *testing.T) string {
	t.Helper()
	listener := listen(t)
	require.NoError(t, listener.Close())
	return listener.Addr().String()
}

// startHanging starts stanza-create on a silent server, and waits until it has
// connected.
func startHanging(t *testing.T, args []string) *exec.Cmd {
	t.Helper()
	address, connected := silentServer(t)
	cmd := command(t, nil, append([]string{"-N", "fb01", "-D", "u@" + address}, args...)...)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	select {
	case conn := <-connected:
		t.Cleanup(func() { _ = conn.Close() })
	case <-time.After(20 * time.Second):
		t.Fatal("stanza-create didn't connect to the server")
	}
	return cmd
}

func TestStanzaLock(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args func(t *testing.T) []string
	}{
		{"in the repository", func(*testing.T) []string { return nil }},
		{"in lock-path", func(t *testing.T) []string { return []string{"-X", t.TempDir()} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"-P", t.TempDir(), "-R", t.TempDir()}, tt.args(t)...)
			args = append(args, "stanza-create")
			run := func(stanza string) result {
				return fbvault(t, append([]string{"-N", stanza, "-D", "u@" + closedAddress(t)}, args...)...)
			}

			first := startHanging(t, args)

			r := run("fb01")
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, "locked")

			r = fbvault(t, append([]string{"-N", "fb01", "-D", "u@" + closedAddress(t)}, append(args[:len(args)-1:len(args)-1], "backup", "-d", "Sales")...)...)
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, "locked", "another command")

			r = run("fb02")
			assert.Equal(t, 1, r.code)
			assert.NotContains(t, r.stderr, "locked", "another stanza")

			require.NoError(t, first.Process.Kill())
			_ = first.Wait() // it was killed
			r = run("fb01")
			assert.Equal(t, 1, r.code)
			assert.NotContains(t, r.stderr, "locked", "after a crash")
		})
	}
}

func TestStanzaCreateInterrupted(t *testing.T) {
	t.Parallel()
	spool := t.TempDir()
	cmd := startHanging(t, []string{"-P", spool, "-R", t.TempDir(), "stanza-create"})
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))

	start := time.Now()
	_ = cmd.Wait() // the exit code is checked below
	assert.Equal(t, 1, cmd.ProcessState.ExitCode())
	assert.Less(t, time.Since(start), 5*time.Second)
	left, err := os.ReadDir(spool)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestStanzaCreateWithoutServer(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	r := fbvault(t, "-N", "fb01", "-D", "u@"+closedAddress(t), "-P", t.TempDir(), "-R", repo, "stanza-create")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "connect")
	assert.NoDirExists(t, filepath.Join(repo, "backup", "fb01"))
}
