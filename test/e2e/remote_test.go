//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"io"
	"net"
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

// remote starts an agent with the tables stanzas, and returns it with a function
// that returns the variables of a command that uses it for a stanza.
func remote(t *testing.T, stanzas string) (*agent, func(stanza, repo string) []string) {
	t.Helper()
	ca := newAuthority(t)
	cert, key := ca.issue(t, "localhost")
	clientCert, clientKey := ca.issue(t, "repository")
	a := startAgentWith(t, ca.file, cert, key, stanzas)
	return a, func(stanza, repo string) []string {
		return []string{
			"FBVAULT_STANZA=" + stanza, "FBVAULT_STANZA_KEY=" + stanzaKey, "FBVAULT_REPO_PATH=" + repo,
			"FBVAULT_AGENT_ADDRESS=localhost", "FBVAULT_AGENT_PORT=" + a.port, "FBVAULT_AGENT_CA_FILE=" + ca.file,
			"FBVAULT_AGENT_CERT_FILE=" + clientCert, "FBVAULT_AGENT_KEY_FILE=" + clientKey,
		}
	}
}

// served returns the table of a stanza in the file of an agent.
func served(name, dsn, password, spool, spoolLocal string) string {
	return fmt.Sprintf("[stanza.%s]\nstanza-key = %q\nsql-dsn = %q\nsql-password = %q\nspool-path = %q\nspool-local-path = %q\n",
		name, stanzaKey, dsn, password, spool, spoolLocal)
}

func TestAgentStanzaCreateAndInfo(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const database = "RemoteInfo"
		createDatabase(t, fb, database)
		a, env := remote(t, served("remote01", fb.DSN(), fb.Password, fb.SpoolPath, fb.SpoolLocalPath)+
			served("password", fb.DSN(), "wr0ng", fb.SpoolPath, fb.SpoolLocalPath)+
			served("spool", fb.DSN(), fb.Password, "/nosuch", fb.SpoolLocalPath)+
			served("folder", fb.DSN(), fb.Password, fb.SpoolPath, "/nosuch"))
		repo := filepath.Join(t.TempDir(), "repo")

		r := fbvaultEnv(t, env("remote01", repo), "stanza-create")
		require.Equal(t, 0, r.code, r.stderr)
		assert.Empty(t, r.stdout)
		assert.Contains(t, r.stderr, "Firebird", "the version of the server")
		assert.DirExists(t, filepath.Join(repo, "backup", "remote01"))
		cleanSpool(t, fb, "remote01")
		r = fbvaultEnv(t, env("remote01", repo), "info", database)
		require.Equal(t, 0, r.code, r.stderr)
		assert.Len(t, table(r.stdout), 1, "no backup yet")

		// The same stanza without the agent.
		local := settings(fb, "remote01", repo)
		for range 2 {
			r := fbvaultEnv(t, local, "backup", "--db", database)
			require.Equal(t, 0, r.code, r.stderr)
		}
		for _, format := range []string{"text", "json"} {
			want := fbvaultEnv(t, local, "info", database, "-o", format)
			require.Equal(t, 0, want.code, want.stderr)
			got := fbvaultEnv(t, env("remote01", repo), "info", database, "-o", format)
			require.Equal(t, 0, got.code, got.stderr)
			assert.Equal(t, want.stdout, got.stdout)
			assert.Contains(t, got.stdout, "F_", "the ID of the second backup")
		}
		assert.NotContains(t, a.log.String(), "level=WARN")

		r = fbvaultEnv(t, env("remote01", repo), "info", "/no such/ü&database=x.fdb")
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "/no such/ü&database=x.fdb")
		assert.Contains(t, r.stderr, "the agent localhost")

		for stanza, want := range map[string]string{"password": "password", "spool": "spool-path", "folder": "spool-local-path"} {
			r := fbvaultEnv(t, env(stanza, repo), "stanza-create")
			assert.Equal(t, 1, r.code, stanza)
			assert.Contains(t, r.stderr, want, stanza)
			assert.Contains(t, r.stderr, "the agent localhost", stanza)
			assert.NoDirExists(t, filepath.Join(repo, "backup", stanza))
			cleanSpool(t, fb, stanza)
			assert.NotContains(t, r.stderr+a.log.String(), "wr0ng")
			assert.NotContains(t, r.stderr+a.log.String(), fb.Password)
		}
	})
}

// The agent waits for a server that never answers.
func TestAgentInterrupted(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		interrupt func(command *exec.Cmd, a *agent) error
		limit     time.Duration
		want      string
		agentRuns bool
	}{
		{"command interrupted", func(c *exec.Cmd, _ *agent) error { return c.Process.Signal(syscall.SIGINT) }, 5 * time.Second, "context canceled", true},
		{"agent stopped", func(_ *exec.Cmd, a *agent) error { return a.cmd.Process.Signal(syscall.SIGTERM) }, 10 * time.Second, "the agent localhost", false},
		{"agent killed", func(_ *exec.Cmd, a *agent) error { return a.cmd.Process.Kill() }, 5 * time.Second, "the agent localhost", false},
		{"agent frozen", func(_ *exec.Cmd, a *agent) error { return a.cmd.Process.Signal(syscall.SIGSTOP) }, time.Minute, "the agent localhost", false},
	} {
		for _, args := range [][]string{{"stanza-create"}, {"info", "Sales"}} {
			t.Run(tt.name+" "+args[0], func(t *testing.T) {
				t.Parallel()
				address, connected := silentServer(t)
				a, env := remote(t, served("sales", "u@"+address, "s3cret", "/s", t.TempDir()))
				repo := t.TempDir()
				if args[0] == "info" {
					require.NoError(t, os.MkdirAll(filepath.Join(repo, "backup", "sales"), 0o750))
				}
				cmd := command(t, env("sales", repo), args...)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				require.NoError(t, cmd.Start())
				ended := make(chan struct{})
				// It ends when the command does: at the latest, killed by the cleanup.
				go func() { defer close(ended); _ = cmd.Wait() }()
				t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
				var conn net.Conn
				select {
				case conn = <-connected:
				case <-time.After(20 * time.Second):
					t.Fatal("the agent doesn't connect to the server")
				}

				require.NoError(t, tt.interrupt(cmd, a))
				select {
				case <-ended:
				case <-time.After(tt.limit):
					t.Fatal("the command still runs")
				}
				assert.Equal(t, 1, cmd.ProcessState.ExitCode())
				assert.Contains(t, stderr.String(), tt.want)
				if !tt.agentRuns {
					return
				}
				// The agent gives up its request to the server.
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
				_, err := io.Copy(io.Discard, conn)
				assert.NotErrorIs(t, err, os.ErrDeadlineExceeded, "it still waits for the server")
			})
		}
	}
}
