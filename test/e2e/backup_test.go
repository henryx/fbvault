//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

const (
	fullID = `^\d{8}-\d{6}F$`
	diffID = `^\d{8}-\d{6}F_\d{8}-\d{6}D$`
)

// backups returns the IDs of the backups in a folder of the repository, the
// oldest first. No other file may be there.
func backups(t *testing.T, folder string) []string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	ids := []string{}
	for _, e := range entries {
		assert.Regexp(t, `^\d{8}-\d{6}([LA]|F(_\d{8}-\d{6}[DI])?)$`, e.Name())
		ids = append(ids, e.Name())
	}
	return ids
}

// addRow adds a row to the table T of a database.
func addRow(t *testing.T, fb *services.Firebird, database string) {
	t.Helper()
	_, err := fb.SQL(t.Context(), database, "insert into t values (1); commit;")
	require.NoError(t, err)
}

func createDatabase(t *testing.T, fb *services.Firebird, alias string) string {
	t.Helper()
	file, err := fb.CreateDatabase(t.Context(), alias)
	require.NoError(t, err)
	return file
}

func TestBackup(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza = "backup01"
		repo := t.TempDir()
		env := settings(fb, stanza, repo)
		createDatabase(t, fb, "Backup")
		folder := filepath.Join(repo, "backup", stanza, "Backup")
		backup := func(args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, append([]string{"backup", "--db", "Backup"}, args...)...)
			assert.Empty(t, r.stdout)
			cleanSpool(t, fb, stanza)
			return r
		}

		r := backup()
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "stanza-create")

		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)

		// Without a full backup, diff makes one. By default it isn't compressed:
		// the server restores the files as they are below.
		addRow(t, fb, "Backup")
		r = backup()
		require.Equal(t, 0, r.code, r.stderr)
		assert.Contains(t, r.stderr, "level=WARN")
		ids := backups(t, folder)
		require.Len(t, ids, 1)
		assert.Regexp(t, fullID, ids[0])
		assert.Contains(t, r.stderr, ids[0])

		addRow(t, fb, "Backup")
		r = backup("-t", "diff", "--compress-type", "none")
		require.Equal(t, 0, r.code, r.stderr)
		assert.NotContains(t, r.stderr, "level=WARN")
		ids = backups(t, folder)
		require.Len(t, ids, 2)
		assert.Regexp(t, diffID, ids[1])
		assert.True(t, strings.HasPrefix(ids[1], ids[0]+"_"))

		// The server can restore the two files.
		restored := path.Join("/var/lib/firebird/data", "backup-restored.fdb")
		args := []string{"fbsvcmgr", "localhost:service_mgr", "user", fb.User, "password", fb.Password,
			"action_nrest", "dbname", restored}
		for i, id := range ids {
			data, err := os.ReadFile(filepath.Join(folder, id, "database.nbk"))
			require.NoError(t, err)
			name := "e2e-backup-" + string(rune('0'+i)) + ".nbk"
			require.NoError(t, os.WriteFile(filepath.Join(fb.SpoolLocalPath, name), data, 0o660))
			args = append(args, "nbk_file", path.Join(fb.SpoolPath, name))
		}
		out, err := fb.Exec(t.Context(), args...)
		require.NoError(t, err, out)
		out, err = fb.SQL(t.Context(), restored, "set heading off; select 'rows=' || count(*) from t;")
		require.NoError(t, err)
		assert.Contains(t, out, "rows=2")

		// A new full backup is the base of the next differential one.
		for _, compression := range []struct{ kind, file, magic string }{
			{"zst", "database.nbk.zst", "\x28\xb5\x2f\xfd"},
			{"gz", "database.nbk.gz", "\x1f\x8b"},
		} {
			r = backup("--type", "full", "--compress-type", compression.kind)
			require.Equal(t, 0, r.code, r.stderr)
			before := len(ids)
			ids = backups(t, folder)
			require.Len(t, ids, before+1)
			last := ids[len(ids)-1]
			assert.Regexp(t, fullID, last)

			data, err := os.ReadFile(filepath.Join(folder, last, compression.file))
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(string(data), compression.magic))
			var info struct {
				SHA256 string `json:"sha256"`
			}
			text, err := os.ReadFile(filepath.Join(folder, last, "backup.json"))
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(text, &info))
			sum := sha256.Sum256(data)
			assert.Equal(t, hex.EncodeToString(sum[:]), info.SHA256)
		}
		full := ids[len(ids)-1]
		r = backup()
		require.Equal(t, 0, r.code, r.stderr)
		ids = backups(t, folder)
		assert.True(t, strings.HasPrefix(ids[len(ids)-1], full+"_"))

		// A full backup made by hand becomes the base of the next ones.
		out, err = fb.Exec(t.Context(), "fbsvcmgr", "localhost:service_mgr", "user", fb.User, "password", fb.Password,
			"action_nbak", "dbname", "Backup", "nbk_file", "/tmp/outside.nbk", "nbk_level", "0")
		require.NoError(t, err, out)
		r = backup()
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "--type full")
		assert.Equal(t, ids, backups(t, folder))
		require.Equal(t, 0, backup("--type", "full").code)
		require.Equal(t, 0, backup().code)
	})
}

func TestBackupByPath(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza = "backup02"
		repo := t.TempDir()
		env := settings(fb, stanza, repo)
		file := createDatabase(t, fb, "BackupPath")
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)

		r := fbvaultEnv(t, env, "backup", "--db", file, "--type", "full")
		require.Equal(t, 0, r.code, r.stderr)
		folder := filepath.Join(repo, "backup", stanza, strings.ReplaceAll(file, "/", "%2F"))
		assert.Len(t, backups(t, folder), 1)

		r = fbvaultEnv(t, env, "backup", "--db", "NoSuchDatabase", "--type", "full")
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "NoSuchDatabase")
		assert.Empty(t, backups(t, filepath.Join(repo, "backup", stanza, "NoSuchDatabase")))
		cleanSpool(t, fb, stanza)
	})
}
