//go:build e2e

package e2e

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// nbackup copies only the first file of a database, without an error.
func TestMoreThanOneFile(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const database = "MultiFile"
		repo := t.TempDir()
		env := settings(fb, "multi01", repo)
		file := createDatabase(t, fb, database)
		folder := filepath.Join(repo, "backup", "multi01", database)
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		addRow(t, fb, database)
		for _, kind := range []string{"full", "diff"} {
			r := fbvaultEnv(t, env, "backup", "--db", database, "--type", kind)
			require.Equal(t, 0, r.code, r.stderr)
		}
		good := backups(t, folder)
		require.Len(t, good, 2)

		second := strings.TrimSuffix(file, ".fdb") + "-second.fdb"
		out, err := fb.SQL(t.Context(), database, "alter database add file '"+second+"' starting at page 1000; commit;")
		require.NoError(t, err, out)
		for _, kind := range []string{"incr", "diff", "full"} {
			r := fbvaultEnv(t, env, "backup", "--db", database, "--type", kind)
			assert.Equal(t, 1, r.code, kind)
			assert.Contains(t, r.stderr, "more than one file", kind)
			assert.Equal(t, good, backups(t, folder), kind)
			cleanSpool(t, fb, "multi01")
		}

		r := fbvaultEnv(t, env, "--mode", "logical", "backup", "--db", database)
		require.Equal(t, 0, r.code, r.stderr)
		id := backups(t, folder)[2]
		copied := strings.TrimSuffix(file, ".fdb") + "-logical.fdb"
		r = fbvaultEnv(t, env, "restore", "--db", database, "--set", id, "--target", copied)
		require.Equal(t, 0, r.code, r.stderr)
		assertRows(t, fb, copied, 1)

		// The backups made before are still good.
		target := strings.TrimSuffix(file, ".fdb") + "-restored.fdb"
		r = fbvaultEnv(t, env, "restore", "--db", database, "--set", good[1], "--target", target)
		require.Equal(t, 0, r.code, r.stderr)
		assertRows(t, fb, target, 1)
	})
}
