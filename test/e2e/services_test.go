//go:build e2e

package e2e

import (
	"crypto/rand"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// The server writes the backups and the user of the tests, who isn't the
// server's, reads and deletes them.
func TestServicesSpool(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const name = "services-spool.nbk"
		local := filepath.Join(fb.SpoolLocalPath, name)

		out, err := fb.Exec(t.Context(), "fbsvcmgr", "localhost:service_mgr",
			"user", fb.User, "password", fb.Password,
			"action_nbak", "dbname", fb.Database,
			"nbk_file", path.Join(fb.SpoolPath, name), "nbk_level", "0")
		require.NoError(t, err, out)

		info, err := os.Stat(local)
		require.NoError(t, err)
		t.Logf("backup file: %s, %d bytes", info.Mode(), info.Size())

		data, err := os.ReadFile(local)
		require.NoError(t, err, "the tests can't read the server's file")
		assert.NotEmpty(t, data)
		require.NoError(t, os.Remove(local))
	})
}

// Firebird 4 can read databases.conf while an alias is being added, and not see
// it until the next change: the file must be replaced, not changed.
func TestServicesAliases(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		// A second name of the file as it is now.
		const before = "/opt/firebird/databases.conf.before"
		out, err := fb.Exec(t.Context(), "ln", "-f", "/opt/firebird/databases.conf", before)
		require.NoError(t, err, out)

		prefix := "ServicesAlias" + rand.Text() // another with -count
		// They end with the databases.
		var all sync.WaitGroup
		for i := range 8 {
			all.Go(func() {
				// It fails if the server doesn't know the alias.
				_, err := fb.CreateDatabase(t.Context(), prefix+strconv.Itoa(i))
				assert.NoError(t, err)
			})
		}
		all.Wait()

		out, err = fb.Exec(t.Context(), "cat", before)
		require.NoError(t, err, out)
		assert.NotContains(t, out, prefix)
	})
}
