//go:build e2e

package e2e

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

func TestEncryptedConnections(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		createDatabase(t, fb, "Encrypted")
		env := append(settings(fb, "encrypted01", t.TempDir()), "FBVAULT_SQL_DSN_ENCRYPT=required")
		for _, args := range [][]string{{"stanza-create"}, {"backup", "--db", "Encrypted"}, {"info", "Encrypted"}} {
			r := fbvaultEnv(t, env, args...)
			assert.Equal(t, 0, r.code, r.stderr)
		}
	})
}

func TestUnencryptedConnections(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		fb, err := servers.Unencrypted(t.Context(), fb.Version)
		require.NoError(t, err)
		createDatabase(t, fb, "Plain")
		repo := t.TempDir()
		env := settings(fb, "plain01", repo)
		commands := [][]string{{"stanza-create"}, {"backup", "--db", "Plain"}, {"info", "Plain"}}
		for _, args := range commands {
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, 0, r.code, r.stderr)
		}
		folder := filepath.Join(repo, "backup", "plain01", "Plain")
		require.Len(t, backups(t, folder), 1)

		// The first two use the Services API, and info the database.
		refused := func(env []string) {
			t.Helper()
			for _, args := range commands {
				r := fbvaultEnv(t, env, args...)
				assert.Equal(t, 1, r.code, r.stderr)
				assert.Contains(t, r.stderr, "not encrypted", args[0])
				assert.Contains(t, r.stderr, "sql-dsn-encrypt", args[0])
				assert.NotContains(t, r.stderr, fb.Password)
			}
			assert.Len(t, backups(t, folder), 1)
			cleanSpool(t, fb, "plain01")
		}
		refused(append(env, "FBVAULT_SQL_DSN_ENCRYPT=required"))
		_, agentEnv := remote(t, served("plain01", fb.DSN(), fb.Password, fb.SpoolPath, fb.SpoolLocalPath)+"sql-dsn-encrypt = \"required\"\n")
		refused(agentEnv("plain01", repo))
	})
}
