//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// table returns the fields of each line of a text output; no field of these
// tests has a space.
func table(output string) [][]string {
	var rows [][]string
	for line := range strings.Lines(output) {
		rows = append(rows, strings.Fields(line))
	}
	return rows
}

func TestHistory(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		env := settings(fb, "history01", t.TempDir())
		run := func(args ...string) result {
			t.Helper()
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, 0, r.code, r.stderr)
			return r
		}
		createDatabase(t, fb, "HistoryB")
		file := createDatabase(t, fb, "HistoryA")
		run("stanza-create")
		assert.Equal(t, [][]string{{"DATABASE", "ID", "MODE", "TYPE", "START", "DURATION", "SIZE", "STORED"}}, table(run("list").stdout))
		assert.JSONEq(t, "[]", run("list", "-o", "json").stdout)

		began := time.Now().UTC().Add(-time.Minute)
		run("backup", "--db", "HistoryB")
		run("backup", "--db", "HistoryA")
		run("backup", "--db", "HistoryA")
		out, err := fb.Exec(t.Context(), "fbsvcmgr", "localhost:service_mgr", "user", fb.User, "password", fb.Password,
			"action_nbak", "dbname", "HistoryA", "nbk_file", "/tmp/history-outside.nbk", "nbk_level", "0")
		require.NoError(t, err, out)
		recent := func(at time.Time) {
			t.Helper()
			assert.WithinRange(t, at, began, time.Now().Add(time.Minute))
			assert.Equal(t, time.UTC, at.Location())
		}

		// list
		var backups []struct {
			ID, Type, Database, GUID, Server, SHA256 string
			BasedOn                                  string `json:"based-on"`
			Start, Stop                              time.Time
			Size                                     int64
			StoredSize                               int64 `json:"stored-size"`
		}
		require.NoError(t, json.Unmarshal([]byte(run("list", "--output", "json").stdout), &backups))
		require.Len(t, backups, 3)
		assert.Equal(t, []string{"HistoryA", "HistoryA", "HistoryB"},
			[]string{backups[0].Database, backups[1].Database, backups[2].Database})
		assert.Equal(t, "full", backups[0].Type)
		assert.Equal(t, "diff", backups[1].Type)
		assert.Equal(t, backups[0].ID, backups[1].BasedOn)
		for _, b := range backups {
			recent(b.Start)
			assert.Positive(t, b.Size)
			assert.Positive(t, b.StoredSize)
			assert.Len(t, b.SHA256, 64)
			assert.Contains(t, b.Server, "Firebird")
		}
		text := run("list", "-d", "HistoryA").stdout
		rows := table(text)
		require.Len(t, rows, 3)
		assert.Equal(t, []string{"HistoryA", backups[0].ID, "physical", "full", backups[0].Start.Format(time.RFC3339)}, rows[1][:5])
		assert.Contains(t, text, "MiB")
		assert.Len(t, table(run("list", "-d", "NoSuch").stdout), 1)

		// info
		var history []struct {
			Number int64
			Level  int
			Time   time.Time
			GUID   string
			SCN    *int64
			File   string
			Backup *string
		}
		require.NoError(t, json.Unmarshal([]byte(run("info", "HistoryA", "-o", "json").stdout), &history))
		require.Len(t, history, 3)
		for i, h := range history {
			assert.Equal(t, int64(i+1), h.Number)
			assert.NotNil(t, h.SCN)
			recent(h.Time)
		}
		assert.Equal(t, []int{0, 1, 0}, []int{history[0].Level, history[1].Level, history[2].Level})
		require.NotNil(t, history[0].Backup)
		assert.Equal(t, backups[0].ID, *history[0].Backup)
		assert.Equal(t, backups[0].GUID, history[0].GUID)
		require.NotNil(t, history[1].Backup)
		assert.Equal(t, backups[1].ID, *history[1].Backup)
		assert.Nil(t, history[2].Backup, "made outside FBVault")
		assert.Equal(t, "/tmp/history-outside.nbk", history[2].File)

		rows = table(run("info", "HistoryA").stdout)
		require.Len(t, rows, 4)
		assert.Equal(t, []string{"NUMBER", "LEVEL", "TIME", "GUID", "BACKUP"}, rows[0])
		assert.Equal(t, []string{"1", "0", history[0].Time.Format(time.RFC3339), history[0].GUID, backups[0].ID}, rows[1])
		assert.Equal(t, "-", rows[3][4])

		// The path is another name, without backups in the repository.
		rows = table(run("info", file).stdout)
		require.Len(t, rows, 4)
		assert.Equal(t, "-", rows[1][4])

		r := fbvaultEnv(t, env, "info", "NoSuchDatabase")
		assert.Equal(t, 1, r.code)
		assert.Empty(t, r.stdout)
		assert.Contains(t, r.stderr, "NoSuchDatabase")
		assert.NotContains(t, r.stderr, fb.Password)
		r = fbvaultEnv(t, append(env, "FBVAULT_SQL_PASSWORD=wr0ng"), "info", "HistoryA")
		assert.Equal(t, 1, r.code)
		assert.NotContains(t, r.stderr, "wr0ng")

		// list doesn't need the server.
		assert.Len(t, table(run("list", "--sql-dsn", "u@"+closedAddress(t)).stdout), 4)
	})
}

func TestListWithoutStanza(t *testing.T) {
	t.Parallel()
	r := fbvault(t, "-N", "fb01", "-D", "u@h", "-P", "/s", "-R", t.TempDir(), "list")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "stanza-create")
}
