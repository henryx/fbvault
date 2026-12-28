package api

import (
	"bytes"
	"errors"
	"io"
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

func TestDefaults(t *testing.T) {
	c, _ := parse(t, "backup", "--db", "Sales")
	assert.Equal(t, "/etc/fbvault/fbvault.toml", c.Config)
	assert.Equal(t, "info", c.LogLevel)
	assert.Equal(t, "zst", c.CompressType)
	assert.Equal(t, "local", c.RepoType)
	assert.Equal(t, "/var/lib/fbvault", c.RepoPath)
	assert.Equal(t, "diff", c.Backup.Type)
}

func TestRunNotImplemented(t *testing.T) {
	tests := map[string][]string{
		"backup":        {"backup", "--db", "Sales"},
		"restore":       {"restore", "--db", "Sales"},
		"stanza-create": {"stanza-create"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			assert.Equal(t, exitFailed, Run(args, "1.2.3", &stdout, &stderr))
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), "level=ERROR")
			assert.Contains(t, stderr.String(), "command="+name)
		})
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestRunOutputError(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, exitFailed, Run([]string{"version"}, "1.2.3", brokenWriter{}, &stderr))
	assert.Contains(t, stderr.String(), "broken pipe")
}

func TestDebugLogHasNoPassword(t *testing.T) {
	var stdout, stderr bytes.Buffer
	assert.Equal(t, exitOK, Run([]string{"-V", "debug", "-W", "s3cret", "version"}, "1.2.3", &stdout, &stderr))
	assert.Equal(t, "fbvault 1.2.3\n", stdout.String())
	assert.Contains(t, stderr.String(), "level=DEBUG")
	assert.NotContains(t, stderr.String(), "s3cret")
}
