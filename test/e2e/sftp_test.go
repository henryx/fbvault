//go:build e2e

package e2e

import (
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// sftpSettings returns the variables of a repository in a new folder of the SFTP
// server.
func sftpSettings(t *testing.T) []string {
	t.Helper()
	server, err := servers.OpenSSH(t.Context())
	require.NoError(t, err)
	return []string{
		"FBVAULT_REPO_TYPE=sftp", "FBVAULT_REPO_PATH=/home/" + services.OpenSSHUser + "/test-" + rand.Text() + "/fbvault",
		"FBVAULT_REPO_SFTP_HOST=" + server.Host, "FBVAULT_REPO_SFTP_PORT=" + server.Port, "FBVAULT_REPO_SFTP_USER=" + services.OpenSSHUser,
		"FBVAULT_REPO_SFTP_PRIVATE_KEY_FILE=" + server.PrivateKeyFile, "FBVAULT_REPO_SFTP_KNOWN_HOSTS_FILE=" + server.KnownHostsFile,
	}
}

func TestSFTP(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		useServerRepository(t, fb, "sftp01", "OnSFTP", sftpSettings(t), `sftp://fbvault@localhost:[0-9]+/home/fbvault/test-[A-Z0-9]+/fbvault`)
	})
}

func TestSFTPInterrupted(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		interruptServerRepository(t, fb, "sftp02", "InterruptedOnSFTP", sftpSettings(t), slowSFTP(t))
	})
}

// slowSFTP returns the variables to reach the SFTP server through a slow proxy,
// as slowS3 does.
func slowSFTP(t *testing.T) []string {
	t.Helper()
	server, err := servers.OpenSSH(t.Context())
	require.NoError(t, err)
	p := startProxy(t, net.JoinHostPort(server.Host, server.Port))
	p.setSlow(true)
	return throughProxy(t, server, p.address)
}

// cutConnections returns the variables to reach the SFTP server through a proxy
// that closes each connection after it has brought some bytes from the server.
func cutConnections(t *testing.T, bytes int64) []string {
	t.Helper()
	server, err := servers.OpenSSH(t.Context())
	require.NoError(t, err)
	listener := listen(t)
	t.Cleanup(func() { _ = listener.Close() })
	// It ends when the listener is closed, and the others with their connections.
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = client.Close() }()
				upstream, err := new(net.Dialer).DialContext(t.Context(), "tcp", net.JoinHostPort(server.Host, server.Port))
				if err != nil {
					return
				}
				defer func() { _ = upstream.Close() }()
				go func() {
					_, _ = io.Copy(upstream, client)
					_ = upstream.Close()
				}()
				_, _ = io.CopyN(client, upstream, bytes)
			}()
		}
	}()
	return throughProxy(t, server, listener.Addr().String())
}

// throughProxy returns the variables to reach the SFTP server through a proxy at
// an address of this host.
func throughProxy(t *testing.T, server *services.OpenSSH, address string) []string {
	t.Helper()
	port := portOf(t, address)
	known, err := os.ReadFile(server.KnownHostsFile)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(file, []byte(strings.Replace(string(known), ":"+server.Port, ":"+port, 1)), 0o600))
	return []string{"FBVAULT_REPO_SFTP_PORT=" + port, "FBVAULT_REPO_SFTP_KNOWN_HOSTS_FILE=" + file}
}

func TestSFTPLostConnections(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "sftp03", "CutOnSFTP"
		createSharedDatabase(t, fb, database)
		addRow(t, fb, database)
		env := append(settings(fb, stanza, ""), sftpSettings(t)...)
		for _, args := range [][]string{{"stanza-create"}, {"-Z", "none", "backup", "--db", database}} {
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, 0, r.code, r.stderr)
		}
		id := list(t, env)[0].ID
		through := func(bytes int64) []string { return append(env[:len(env):len(env)], cutConnections(t, bytes)...) }

		// Less than the data, and more than the small files.
		resumed := through(500_000)
		r := fbvaultEnv(t, resumed, "verify", "-o", "json")
		assert.Equal(t, 0, r.code, r.stderr)
		target := fb.DataPath + "/sftp-resumed.fdb"
		r = fbvaultEnv(t, resumed, "restore", "--db", database, "--set", id, "--target", target)
		if assert.Equal(t, 0, r.code, r.stderr) {
			assertRows(t, fb, target, 1)
		}

		// Not enough for any data.
		r = fbvaultEnv(t, through(20_000), "verify", "-o", "json")
		assert.Equal(t, 1, r.code)
		assert.Equal(t, []string{"unreadable"}, results(parseVerified(t, r)), r.stderr)
		r = fbvaultEnv(t, env, "verify")
		assert.Equal(t, 0, r.code, r.stderr)
	})
}

func TestSFTPProblems(t *testing.T) {
	t.Parallel()
	if reason, err := services.Unavailable(t.Context()); err != nil {
		t.Fatal(err)
	} else if reason != "" {
		t.Skip(reason)
	}
	right := append([]string{"FBVAULT_STANZA=fb01"}, sftpSettings(t)...)
	r := fbvaultEnv(t, right, "list")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "stanza-create")
	empty := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	tests := []struct{ name, variable, want string }{
		{"wrong user", "FBVAULT_REPO_SFTP_USER=nosuch", "unable to authenticate"},
		{"unknown server", "FBVAULT_REPO_SFTP_KNOWN_HOSTS_FILE=" + empty, "key is unknown"},
		{"no server", "FBVAULT_REPO_SFTP_PORT=1", "refused"},
		{"not a key", "FBVAULT_REPO_SFTP_PRIVATE_KEY_FILE=" + empty, "private key"},
		{"missing key", "FBVAULT_REPO_SFTP_PRIVATE_KEY_FILE=/nosuch", "private key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fbvaultEnv(t, append(right[:len(right):len(right)], tt.variable, "FBVAULT_REPO_SFTP_PRIVATE_KEY_PASSPHRASE="), "-V", "debug", "list")
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, tt.want)
		})
	}
	r = fbvaultEnv(t, append(right[:len(right):len(right)], "FBVAULT_REPO_PATH=/root/fbvault", "FBVAULT_SQL_DSN=u@localhost:1", "FBVAULT_SPOOL_PATH=/tmp"), "stanza-create")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "denied")
}
