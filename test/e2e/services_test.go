//go:build e2e

package e2e

import (
	"os"
	"path"
	"path/filepath"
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
