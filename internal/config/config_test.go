package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noEnv(string) (string, bool) { return "", false }

func env(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func write(t *testing.T, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "fbvault.toml")
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

const full = `log-level = "warn"
[stanza.fb01]
sql-dsn = "backup@db.example.com:3051"
sql-password = "file-password"
sql-dsn-encrypt = "required"
spool-path = "/file/spool"
spool-local-path = "/file/local"
mode = "archive"
data-path = "/file/data"
compress-type = "gz"
lock-path = "/file/lock"
[stanza.fb01.repo]
type = "local"
path = "/file/repo"
retention-full = 4
expire-auto = true
[stanza.broken]
nosuch = 1
`

func TestLoadFile(t *testing.T) {
	c, err := Load(t.Context(), Sources{
		File: write(t, full), Flags: map[string]string{"stanza": "fb01"}, LookupEnv: noEnv,
	}, UsesFiles)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		LogLevel: slog.LevelWarn, Stanza: "fb01",
		SQLDSN:      DSN{User: "backup", Host: "db.example.com", Port: 3051},
		SQLPassword: "file-password", SQLDSNEncrypt: EncryptionRequired,
		SpoolPath: "/file/spool", SpoolLocalPath: "/file/local",
		Mode: "archive", DataPath: "/file/data", DataLocalPath: "/file/data",
		CompressType: "gz", LockPath: "/file/lock",
		RepoType: "local", RepoPath: "/file/repo", RetentionFull: 4, ExpireAuto: true,
	}, c)
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(t.Context(), Sources{
		File:      write(t, ""),
		Flags:     map[string]string{"stanza": "fb01", "sql-dsn": "u@h", "spool-path": "/spool"},
		LookupEnv: noEnv,
	}, UsesFiles)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		LogLevel: slog.LevelInfo, Stanza: "fb01", SQLDSN: DSN{User: "u", Host: "h", Port: 3050},
		SQLDSNEncrypt: EncryptionEnabled,
		SpoolPath:     "/spool", SpoolLocalPath: "/spool", Mode: "physical", CompressType: "none",
		RepoType: "local", RepoPath: "/var/lib/fbvault",
	}, c)
}

// The e2e tests can't see the password.
func TestLoadPasswordPrecedence(t *testing.T) {
	src := Sources{File: write(t, full), Flags: map[string]string{"stanza": "fb01"}, LookupEnv: noEnv}
	load := func() string {
		c, err := Load(t.Context(), src, UsesFiles)
		require.NoError(t, err)
		return string(c.SQLPassword)
	}
	assert.Equal(t, "file-password", load())
	src.LookupEnv = env(map[string]string{"FBVAULT_SQL_PASSWORD": ""})
	assert.Equal(t, "file-password", load(), "an empty variable is the same as none")
	src.LookupEnv = env(map[string]string{"FBVAULT_SQL_PASSWORD": "env-password"})
	assert.Equal(t, "env-password", load())
	src.Flags["sql-password"] = "flag-password"
	assert.Equal(t, "flag-password", load())
}

func TestParseFileErrors(t *testing.T) {
	tests := []struct{ name, content, want string }{
		{"stanza is not a table", `stanza = "fb01"`, "stanza must be a table"},
		{"the stanza is not a table", "[stanza]\nfb01 = 1", "stanza.fb01 must be a table"},
		{"repo is not a table", "[stanza.fb01]\nrepo = \"/srv\"", "stanza.fb01.repo must be a table"},
		{"not a string", "[stanza.fb01]\nspool-path = 1", "[stanza.fb01] spool-path: must be a string"},
		{"empty", "[stanza.fb01]\nspool-path = \"\"", "[stanza.fb01] spool-path: must not be empty"},
		{"unknown repository type", "[stanza.fb01.repo]\ntype = \"ftp\"", `[stanza.fb01.repo] type: must be one of local, s3, sftp, not "ftp"`},
		{"no backup to keep", "[stanza.fb01.repo]\nretention-full = 0", `[stanza.fb01.repo] retention-full: must be a number, 1 or more, not "0"`},
		{"not a number", "[stanza.fb01.repo]\nretention-full = \"4\"", "[stanza.fb01.repo] retention-full: must be a number"},
		{"not a boolean", "[stanza.fb01.repo]\nexpire-auto = \"true\"", "[stanza.fb01.repo] expire-auto: must be true or false, without quotes"},
		{"port in quotes", "[stanza.fb01.agent]\nport = \"8050\"", "[stanza.fb01.agent] port: must be a number"},
		{"unknown name", "nosuch = 1", `unknown name "nosuch"`},
		{"duplicate name", "log-level = \"info\"\nlog-level = \"warn\"", "line 2 is not valid TOML"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			top, err := decode(tt.content)
			if err == nil {
				_, err = (&file{top: top}).stanza("fb01")
			}
			assert.EqualError(t, err, tt.want)
		})
	}
}

func TestParseDSN(t *testing.T) {
	valid := map[string]DSN{
		"backup@db.example.com":      {"backup", "db.example.com", 3050},
		"backup@db.example.com:3051": {"backup", "db.example.com", 3051},
		"SYSDBA@192.0.2.1":           {"SYSDBA", "192.0.2.1", 3050},
		"SYSDBA@[2001:db8::1]":       {"SYSDBA", "2001:db8::1", 3050},
		"SYSDBA@[2001:db8::1]:3051":  {"SYSDBA", "2001:db8::1", 3051},
	}
	for s, want := range valid {
		t.Run(s, func(t *testing.T) {
			got, err := parseDSN(s)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			again, err := parseDSN(got.String())
			require.NoError(t, err)
			assert.Equal(t, want, again)
		})
	}
	for _, s := range []string{
		"", "db.example.com", "@db", "u@", "u@:3050", "u@h:", "u@h:0", "u@h:65536", "u@h:x",
		"u:s3cret@h", "u@s3cret@h", "u@h/db", "u@2001:db8::1", "u@[]",
	} {
		t.Run("wrong "+s, func(t *testing.T) {
			_, err := parseDSN(s)
			assert.Equal(t, errDSN, err)
		})
	}
}

func TestStanzaNames(t *testing.T) {
	for _, s := range []string{"fb01", "FB-01", "db.example_com"} {
		require.NoError(t, checkStanza(s), s)
	}
	for _, s := range []string{"", ".", "..", "../fb01", "a/b", `a\b`, "-a", "a b", "a\n"} {
		assert.Error(t, checkStanza(s), s)
	}
}

func TestPasswordIsHidden(t *testing.T) {
	c := &Config{Stanza: "fb01", SQLPassword: "s3cret"}
	var out bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&out, nil), slog.NewJSONHandler(&out, nil)} {
		slog.New(h).Info("test", "pointer", c, "value", *c, "password", c.SQLPassword)
	}
	data, err := json.Marshal(c)
	require.NoError(t, err)
	out.Write(data)
	fmt.Fprintf(&out, "%v %+v %#v %s %q", *c, *c, *c, c.SQLPassword, c.SQLPassword)
	assert.NotContains(t, out.String(), "s3cret")
}
