//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

type verified struct {
	Database, ID, Result, Message string
	Mode, Type                    *string
}

func parseVerified(t *testing.T, r result) []verified {
	t.Helper()
	var list []verified
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &list), r.stderr)
	return list
}

func results(list []verified) []string {
	values := []string{}
	for _, v := range list {
		values = append(values, v.Result)
	}
	return values
}

func TestVerify(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		repo := t.TempDir()
		env := settings(fb, "verify01", repo)
		createDatabase(t, fb, "Verify")
		run := func(code int, args ...string) result {
			t.Helper()
			// It must not need the server or the spool folder.
			r := fbvaultEnv(t, append(env, "FBVAULT_SQL_DSN=u@"+closedAddress(t), "FBVAULT_SPOOL_LOCAL_PATH=/nosuch"), args...)
			require.Equal(t, code, r.code, r.stderr)
			return r
		}
		require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
		assert.Equal(t, [][]string{{"DATABASE", "ID", "MODE", "TYPE", "RESULT", "MESSAGE"}}, table(run(0, "verify").stdout))
		assert.JSONEq(t, "[]", run(0, "verify", "-o", "json").stdout)
		for _, args := range [][]string{
			{"--type", "full"}, {"--type", "diff", "-Z", "zst"}, {"--type", "incr", "-Z", "gz"}, {"--mode", "logical"}, {"--type", "full"},
		} {
			r := fbvaultEnv(t, env, append([]string{"backup", "--db", "Verify"}, args...)...)
			require.Equal(t, 0, r.code, r.stderr)
		}
		listed := list(t, env)
		require.Len(t, listed, 5)

		r := run(0, "verify")
		assert.Equal(t, []string{"ok", "ok", "ok", "ok", "ok"}, column(r, 4))
		for _, b := range listed {
			assert.Contains(t, r.stderr, b.ID, "the log")
		}
		all := parseVerified(t, run(0, "verify", "--output", "json"))
		assert.Equal(t, verified{Database: "Verify", ID: listed[1].ID, Result: "ok", Mode: &listed[1].Mode, Type: &listed[1].Type}, all[1])

		// One byte of the differential backup, and the description of the last.
		folder := filepath.Join(repo, "backup", "verify01", "Verify")
		data := filepath.Join(folder, listed[1].ID, listed[1].File)
		content, err := os.ReadFile(data)
		require.NoError(t, err)
		content[len(content)/2] ^= 0xff
		require.NoError(t, os.WriteFile(data, content, 0o600))
		damage(t, filepath.Join(folder, listed[4].ID, "backup.json"))

		all = parseVerified(t, run(1, "verify", "-o", "json"))
		require.Equal(t, []string{"ok", "damaged", "unusable", "ok", "damaged"}, results(all))
		assert.Contains(t, all[1].Message, "checksum")
		assert.Contains(t, all[2].Message, listed[1].ID)
		assert.Contains(t, all[4].Message, "backup.json")
		assert.Nil(t, all[4].Mode)
		assert.Equal(t, []string{"ok", "damaged", "unusable", "ok", "damaged"}, column(run(1, "verify"), 4))

		assert.Equal(t, []string{"ok"}, column(run(0, "verify", "-d", "Verify", "-s", listed[0].ID), 4))
		assert.Equal(t, []string{"ok", "damaged", "unusable"}, column(run(1, "verify", "-d", "Verify", "-s", listed[2].ID), 4))
		assert.Empty(t, column(run(0, "verify", "--db", "Another"), 4))
		assert.Contains(t, run(1, "verify", "--db", "Verify", "--set", "nosuch").stderr, "nosuch")
	})
}

func TestVerifyUsage(t *testing.T) {
	t.Parallel()
	args := []string{"-N", "fb01", "-D", "u@h", "-P", "/spool", "-R", t.TempDir(), "verify"}
	r := fbvault(t, append(args, "--set", "20261217-150000F")...)
	assert.Equal(t, 2, r.code)
	assert.Contains(t, r.stderr, "--db")
	r = fbvault(t, args...)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "stanza-create")
}
