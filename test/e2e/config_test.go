//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	password = "s3cret"

	validConfig = `log-level = "debug"

[stanza.fb01]
sql-dsn = "file@db.example.com:3051"
sql-password = "s3cret"
sql-dsn-encrypt = "required"
spool-path = "/file/spool"
spool-local-path = "/file/local"
mode = "archive"
data-path = "/file/data"
data-local-path = "/file/data-local"
compress-type = "gz"
lock-path = "/file/lock"

[stanza.fb01.repo]
type = "local"
path = "/file/repo"
retention-full = 7

[stanza.fb02]
sql-dsn = "other@db2.example.com"
spool-path = "/other/spool"
`
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "fbvault.toml")
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

// logged checks that the settings a command logs at level debug have a value.
// A backup ends with 1, not 2, when its settings are right.
func logged(t *testing.T, r result, setting, value string) {
	t.Helper()
	assert.NotEqual(t, 2, r.code, r.stderr)
	assert.Contains(t, r.stderr+" ", fmt.Sprintf("settings.%s=%s", setting, value))
	assert.NotContains(t, r.stdout+r.stderr, password)
}

// Each setting comes from the flag, then the variable, the file and the default.
func TestSettingPrecedence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		short           string
		flag, env, file string
	}{
		{"sql-dsn", "-D", "flag@db.example.com:3050", "env@db.example.com:3050", "file@db.example.com:3051"},
		{"sql-dsn-encrypt", "-Q", "required", "enabled", "required"},
		{"spool-path", "-P", "/flag/spool", "/env/spool", "/file/spool"},
		{"spool-local-path", "-L", "/flag/local", "/env/local", "/file/local"},
		{"mode", "-M", "physical", "logical", "archive"},
		{"data-path", "-A", "/flag/data", "/env/data", "/file/data"},
		{"data-local-path", "-B", "/flag/dl", "/env/dl", "/file/data-local"},
		{"compress-type", "-Z", "none", "zst", "gz"},
		{"lock-path", "-X", "/flag/lock", "/env/lock", "/file/lock"},
		{"repo-type", "-T", "local", "local", "local"},
		{"repo-path", "-R", "/flag/repo", "/env/repo", "/file/repo"},
		{"repo-retention-full", "-F", "3", "5", "7"},
	}
	config := writeConfig(t, validConfig)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := []string{"FBVAULT_" + strings.ToUpper(strings.ReplaceAll(tt.name, "-", "_")) + "=" + tt.env}
			args := []string{"-C", config, "-N", "fb01", "backup", "--db", "Sales"}

			logged(t, fbvault(t, args...), tt.name, tt.file)
			logged(t, fbvaultEnv(t, env, args...), tt.name, tt.env)
			logged(t, fbvaultEnv(t, env, append([]string{"--" + tt.name, tt.flag}, args...)...), tt.name, tt.flag)
			logged(t, fbvaultEnv(t, env, append([]string{tt.short, tt.flag}, args...)...), tt.name, tt.flag)
		})
	}
}

// Unlike the other settings, the flag needs no value.
func TestExpireAutoPrecedence(t *testing.T) {
	t.Parallel()
	const name = "repo-expire-auto"
	config := writeConfig(t, strings.Replace(validConfig, "retention-full = 7", "retention-full = 7\nexpire-auto = true", 1))
	args := []string{"-C", config, "-N", "fb01", "backup", "--db", "Sales"}
	env := []string{"FBVAULT_REPO_EXPIRE_AUTO=false"}

	logged(t, fbvault(t, "-C", writeConfig(t, validConfig), "-N", "fb01", "backup", "--db", "Sales"), name, "false")
	logged(t, fbvault(t, args...), name, "true")
	logged(t, fbvaultEnv(t, env, args...), name, "false")
	logged(t, fbvaultEnv(t, env, append([]string{"--" + name}, args...)...), name, "true")
	logged(t, fbvaultEnv(t, env, append([]string{"-E"}, args...)...), name, "true")
	logged(t, fbvault(t, append([]string{"--" + name + "=false"}, args...)...), name, "false")
}

func TestStanzaPrecedence(t *testing.T) {
	t.Parallel()
	config := writeConfig(t, validConfig)
	args := []string{"-C", config, "backup", "--db", "Sales"}
	env := []string{"FBVAULT_STANZA=fb02"}
	logged(t, fbvaultEnv(t, env, args...), "sql-dsn", "other@db2.example.com:3050")
	logged(t, fbvaultEnv(t, env, append([]string{"-N", "fb01"}, args...)...), "sql-dsn", "file@db.example.com:3051")
}

func TestLogLevelPrecedence(t *testing.T) {
	t.Parallel()
	config := writeConfig(t, validConfig)
	args := []string{"-C", config, "-N", "fb01", "backup", "--db", "Sales"}
	debug := func(r result) bool { return strings.Contains(r.stderr, "level=DEBUG") }

	assert.True(t, debug(fbvault(t, args...)), "file")
	assert.False(t, debug(fbvaultEnv(t, []string{"FBVAULT_LOG_LEVEL=error"}, args...)), "variable")
	assert.True(t, debug(fbvaultEnv(t, []string{"FBVAULT_LOG_LEVEL=error"}, append([]string{"-V", "debug"}, args...)...)), "flag")
}

func TestSettingDefaults(t *testing.T) {
	t.Parallel()
	config := writeConfig(t, validConfig)
	r := fbvault(t, "-C", config, "-N", "fb02", "backup", "--db", "Sales")
	logged(t, r, "sql-dsn", "other@db2.example.com:3050")
	logged(t, r, "spool-local-path", "/other/spool")
	logged(t, r, "sql-dsn-encrypt", "enabled")
	logged(t, r, "mode", "physical")
	logged(t, r, "compress-type", "none")
	logged(t, r, "repo-type", "local")
	logged(t, r, "repo-path", "/var/lib/fbvault")
}

func TestStanzaNotInFile(t *testing.T) {
	t.Parallel()
	env := []string{"FBVAULT_SQL_PASSWORD=" + password, "FBVAULT_SPOOL_PATH=/env/spool"}
	args := []string{"-V", "debug", "-N", "fb03", "-D", "flag@db.example.com", "backup", "--db", "Sales"}

	r := fbvaultEnv(t, env, append([]string{"-C", writeConfig(t, validConfig)}, args...)...)
	logged(t, r, "sql-dsn", "flag@db.example.com:3050")

	t.Run("without the default file", func(t *testing.T) {
		if _, err := os.Stat("/etc/fbvault/fbvault.toml"); err == nil {
			t.Skip("this host has a configuration file")
		}
		logged(t, fbvaultEnv(t, env, args...), "sql-dsn", "flag@db.example.com:3050")
	})
}

func TestWrongConfiguration(t *testing.T) {
	t.Parallel()
	const stanza = "[stanza.fb01]\nsql-dsn = \"u@h\"\nspool-path = \"/s\"\n"
	tests := []struct {
		name   string
		config string
		env    []string
		args   []string
		want   []string // in standard error
	}{
		{name: "no stanza", config: stanza, want: []string{"stanza"}},
		{name: "missing settings", config: "[stanza.fb01]\n", args: []string{"-N", "fb01"}, want: []string{"sql-dsn", "spool-path"}},
		{name: "unknown top-level name", config: "sql-dsn = \"u@h\"\n" + stanza, args: []string{"-N", "fb01"}, want: []string{"sql-dsn"}},
		{name: "unknown stanza name", config: stanza + "repo-path = \"/r\"\n", args: []string{"-N", "fb01"}, want: []string{"stanza.fb01", "repo-path"}},
		{name: "unknown repo name", config: stanza + "[stanza.fb01.repo]\nrepo-path = \"/r\"\n", args: []string{"-N", "fb01"}, want: []string{"stanza.fb01.repo", "repo-path"}},
		{name: "wrong value in the file", config: stanza + "compress-type = \"rar\"\n", args: []string{"-N", "fb01"}, want: []string{"compress-type", "rar"}},
		{name: "wrong value in a variable", config: stanza, env: []string{"FBVAULT_COMPRESS_TYPE=rar"}, args: []string{"-N", "fb01"}, want: []string{"FBVAULT_COMPRESS_TYPE", "rar"}},
		{name: "no backup to keep", config: stanza, args: []string{"-N", "fb01", "-F", "0"}, want: []string{"--repo-retention-full"}},
		{name: "expire-auto isn't a boolean", config: stanza + "[stanza.fb01.repo]\nexpire-auto = \"true\"\n", args: []string{"-N", "fb01"}, want: []string{"expire-auto", "true or false"}},
		{name: "expire-auto without retention", config: stanza, args: []string{"-N", "fb01", "-E"}, want: []string{"repo-retention-full", "repo-expire-auto"}},
		{name: "retention isn't a number", config: stanza + "[stanza.fb01.repo]\nretention-full = \"4\"\n", args: []string{"-N", "fb01"}, want: []string{"retention-full", "number"}},
		{name: "wrong type", config: "[stanza.fb01]\nsql-password = [\"s3cret\"]\n", args: []string{"-N", "fb01"}, want: []string{"sql-password"}},
		{name: "wrong stanza name", config: stanza, args: []string{"-N", "../fb01"}, want: []string{"--stanza"}},
		{name: "wrong DSN", config: stanza, args: []string{"-N", "fb01", "-D", "db.example.com"}, want: []string{"--sql-dsn"}},
		{name: "wrong encryption", config: stanza, args: []string{"-N", "fb01", "--sql-dsn-encrypt", "disabled"}, want: []string{"--sql-dsn-encrypt", "enabled, required"}},
		{name: "password in the DSN", config: stanza, args: []string{"-N", "fb01", "-D", "u:s3cret@h"}, want: []string{"--sql-dsn"}},
		{name: "not TOML", config: "[stanza.fb01]\nsql-password = s3cret\n", args: []string{"-N", "fb01"}, want: []string{"line 2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"-C", writeConfig(t, tt.config)}, tt.args...)
			r := fbvaultEnv(t, tt.env, append(args, "backup", "--db", "Sales")...)
			assert.Equal(t, 2, r.code)
			assert.Empty(t, r.stdout)
			for _, want := range tt.want {
				assert.Contains(t, r.stderr, want)
			}
			assert.NotContains(t, r.stderr, password)
		})
	}
}

func TestMissingConfigFile(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "missing.toml")
	r := fbvault(t, "-C", file, "-N", "fb01", "-D", "u@h", "-P", "/s", "backup", "--db", "Sales")
	assert.Equal(t, 2, r.code)
	assert.Contains(t, r.stderr, file)

	r = fbvault(t, "-C", "", "-N", "fb01", "-D", "u@h", "-P", "/s", "backup", "--db", "Sales")
	assert.Equal(t, 2, r.code)
	assert.Contains(t, r.stderr, "--config")
}

// They work without a configuration, or with a wrong one.
func TestCommandsWithoutConfiguration(t *testing.T) {
	t.Parallel()
	config := writeConfig(t, "not TOML")
	for _, command := range []string{"version", "help"} {
		assert.Equal(t, 0, fbvault(t, "-C", config, command).code, command)
	}
}
