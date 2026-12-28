//go:build e2e

package e2e

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

const incrID = `^\d{8}-\d{6}F_\d{8}-\d{6}I$`

func TestIncremental(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const (
			stanza   = "incr01"
			database = "Incremental"
			target   = "/var/lib/firebird/data/incremental-copy.fdb"
		)
		repo := t.TempDir()
		env := settings(fb, stanza, repo)
		file := createDatabase(t, fb, database)
		folder := filepath.Join(repo, "backup", stanza, database)
		run := func(code int, args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, append(args, "--db", database)...)
			require.Equal(t, code, r.code, r.stderr)
			cleanSpool(t, fb, stanza)
			return r
		}
		rows := 0
		rowsOf := map[string]int{} // of the database at the time of each backup
		// backup adds a row, makes a backup and returns its ID.
		backup := func(kind string) string {
			t.Helper()
			addRow(t, fb, database)
			rows++
			before := backups(t, folder)
			run(0, "backup", "--type", kind)
			for _, id := range backups(t, folder) {
				if _, known := rowsOf[id]; !known {
					rowsOf[id] = rows
					assert.Len(t, backups(t, folder), len(before)+1)
					return id
				}
			}
			t.Fatal("no new backup")
			return ""
		}
		// refused makes a backup that must fail, and store nothing.
		refused := func(advice string) {
			t.Helper()
			before := backups(t, folder)
			r := run(1, "backup", "--type", "incr")
			assert.Contains(t, r.stderr, "--type "+advice)
			assert.Equal(t, before, backups(t, folder))
		}
		restores := func(id string) {
			t.Helper()
			run(0, "restore", "--set", id, "--target", target)
			assertRows(t, fb, target, rowsOf[id])
			out, err := fb.Exec(t.Context(), "rm", target)
			require.NoError(t, err, out)
		}
		chain := func(id string) []string {
			t.Helper()
			ids := []string{}
			for path := range strings.Lines(run(0, "restore", "--set", id, "--list-files").stdout) {
				ids = append(ids, filepath.Base(filepath.Dir(path)))
			}
			return ids
		}
		byHand := func(level int) {
			t.Helper()
			out, err := fb.Exec(t.Context(), "fbsvcmgr", "localhost:service_mgr", "user", fb.User, "password", fb.Password,
				"action_nbak", "dbname", database, "nbk_file", "/tmp/incr-by-hand-"+strconv.Itoa(len(rowsOf))+".nbk",
				"nbk_level", strconv.Itoa(level))
			require.NoError(t, err, out)
		}
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)

		// Without a full backup, incr makes one. Then each is based on the one
		// before it, and any of them can be restored.
		full := backup("incr")
		assert.Regexp(t, fullID, full)
		monday, tuesday, wednesday := backup("incr"), backup("incr"), backup("incr")
		for _, id := range []string{monday, tuesday, wednesday} {
			assert.Regexp(t, incrID, id)
			assert.True(t, strings.HasPrefix(id, full+"_"))
		}
		assert.Equal(t, []string{full, monday, tuesday, wednesday}, chain(wednesday))
		assert.Equal(t, []string{full, monday, tuesday}, chain(tuesday))
		for id := range rowsOf {
			restores(id)
		}

		// A differential backup starts a shorter chain from the full one.
		diff := backup("diff")
		assert.Regexp(t, diffID, diff)
		friday := backup("incr")
		assert.Equal(t, []string{full, diff}, chain(diff))
		assert.Equal(t, []string{full, diff, friday}, chain(friday))
		restores(friday)
		restores(wednesday)

		var listed []struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			BasedOn string `json:"based-on"`
		}
		require.NoError(t, json.Unmarshal([]byte(run(0, "list", "-o", "json").stdout), &listed))
		require.Len(t, listed, 6)
		assert.Equal(t, "incr", listed[5].Type)
		assert.Equal(t, diff, listed[5].BasedOn)
		assert.Equal(t, tuesday, listed[3].BasedOn)

		// delete never leaves a backup without those it needs.
		r := run(1, "delete", "--set", monday)
		assert.Contains(t, r.stderr, tuesday)
		assert.Contains(t, r.stderr, wednesday)
		assert.NotContains(t, r.stderr, friday)
		run(0, "delete", "--set", monday, "--cascade")
		assert.Equal(t, []string{full, diff, friday}, backups(t, folder))
		// Without the last one, the next is based on the one before it.
		run(0, "delete", "--set", friday)
		delete(rowsOf, friday) // the next one has its ID if it starts in the same second
		saturday := backup("incr")
		assert.Equal(t, []string{full, diff, saturday}, chain(saturday))
		restores(saturday)

		// A backup made by hand at the level of the last one replaces it as the
		// base; one at another level doesn't matter.
		byHand(0)
		sunday := backup("incr")
		restores(sunday)
		byHand(3)
		refused("diff")
		run(1, "backup", "--type", "diff") // because of the level 0 one
		full2 := backup("full")
		byHand(0)
		refused("full")
		full3 := backup("full")
		last := backup("incr")
		restores(last)

		// expire keeps or deletes whole chains.
		run(0, "-F", "2", "expire")
		assert.Equal(t, []string{full2, full3, last}, backups(t, folder))
		run(0, "-F", "1", "expire")
		assert.Equal(t, []string{full3, last}, backups(t, folder))
		restores(last)

		// A restored database doesn't have the last backup in its history.
		out, err := fb.Exec(t.Context(), "rm", file)
		require.NoError(t, err, out)
		run(0, "restore")
		rows = rowsOf[last]
		refused("diff")
		diff = backup("diff")
		restores(diff)
		restores(backup("incr"))
	})
}
