package api

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parse(t *testing.T, args ...string) (cli, *kong.Kong) {
	t.Helper()
	var c cli
	parser, err := newParser(&c, io.Discard, io.Discard, func(int) {})
	require.NoError(t, err)
	_, err = parser.Parse(args)
	require.NoError(t, err)
	return c, parser
}

func TestShortFlags(t *testing.T) {
	_, parser := parse(t, "version")
	for _, flag := range parser.Model.Flags {
		if flag.Name == "help" {
			continue
		}
		if strings.HasPrefix(flag.Name, "repo-s3-") || strings.HasPrefix(flag.Name, "repo-sftp-") {
			assert.Zero(t, flag.Short, "--%s: there are no letters left for them", flag.Name)
			continue
		}
		assert.True(t, unicode.IsUpper(flag.Short), "global flag --%s has the short form %q", flag.Name, flag.Short)
	}
	for _, command := range parser.Model.Children {
		for _, flag := range command.Flags {
			assert.True(t, unicode.IsLower(flag.Short), "flag --%s of %s has the short form %q", flag.Name, command.Name, flag.Short)
		}
	}
}

// The two command lines are the example of the README.
func TestLongAndShortFlags(t *testing.T) {
	long, _ := parse(t, "--repo-path", "/srv/backup", "--stanza", "fb01",
		"restore", "--db", "Sales", "--set", "20261217-150000F", "--list-files")
	short, _ := parse(t, "-R", "/srv/backup", "-N", "fb01",
		"restore", "-d", "Sales", "-s", "20261217-150000F", "-f")

	assert.Equal(t, long, short)
	assert.Equal(t, "/srv/backup", long.RepoPath)
	assert.Equal(t, "fb01", long.Stanza)
	assert.Equal(t, restoreCmd{DB: "Sales", Set: "20261217-150000F", ListFiles: true}, long.Restore)
}

func noEnv(string) (string, bool) { return "", false }

// globalFlags finds only those given.
func TestGlobalFlags(t *testing.T) {
	var c cli
	parser, err := newParser(&c, io.Discard, io.Discard, func(int) {})
	require.NoError(t, err)
	parsed, err := parser.Parse([]string{"-R", "/srv/backup", "backup", "-N", "fb01", "--db", "Sales", "-E"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"repo-path": "/srv/backup", "stanza": "fb01", "repo-expire-auto": "true"}, globalFlags(parsed))
	assert.Equal(t, "diff", c.Backup.Type)
}

func TestRunCommandFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	file := filepath.Join(t.TempDir(), "fbvault.toml")
	require.NoError(t, os.WriteFile(file, []byte("[stanza.fb01]\nsql-dsn = \"u@h\"\nspool-path = \"/spool\"\n"), 0o600))
	args := []string{"-C", file, "-N", "fb01", "-R", t.TempDir(), "restore", "--db", "Sales"}
	assert.Equal(t, exitFailed, Run(t.Context(), args, "1.2.3", noEnv, &stdout, &stderr))
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "level=ERROR")
	assert.Contains(t, stderr.String(), "command=restore")
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestRunOutputError(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, exitFailed, Run(t.Context(), []string{"version"}, "1.2.3", noEnv, brokenWriter{}, &stderr))
	assert.Contains(t, stderr.String(), "broken pipe")
}

func TestDebugLogHasNoPassword(t *testing.T) {
	var stdout, stderr bytes.Buffer
	assert.Equal(t, exitOK, Run(t.Context(), []string{"-V", "debug", "-W", "s3cret", "version"}, "1.2.3", noEnv, &stdout, &stderr))
	assert.Equal(t, "fbvault 1.2.3\n", stdout.String())
	assert.Contains(t, stderr.String(), "level=DEBUG")
	assert.NotContains(t, stderr.String(), "s3cret")
}
