//go:build e2e

package e2e

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// result is what a run of the binary printed and how it ended.
type result struct {
	stdout, stderr string
	code           int
}

// fbvault runs the binary under test, without the FBVAULT_* variables of the
// environment.
func fbvault(t *testing.T, args ...string) result {
	t.Helper()
	return fbvaultEnv(t, nil, args...)
}

// fbvaultEnv is fbvault with the variables env, as NAME=value.
func fbvaultEnv(t *testing.T, env []string, args ...string) result {
	t.Helper()
	cmd := command(t, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		require.NoError(t, err)
	}
	return result{stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
}

// command returns the command that fbvaultEnv runs.
func command(t *testing.T, env []string, args ...string) *exec.Cmd {
	t.Helper()
	bin := os.Getenv("TEST_BIN")
	require.NotEmpty(t, bin, "TEST_BIN is not set: run the tests with make")

	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Env = []string{}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "FBVAULT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

func TestVersion(t *testing.T) {
	t.Parallel()
	r := fbvault(t, "version")
	assert.Equal(t, 0, r.code)
	assert.Regexp(t, `^fbvault \S+\n$`, r.stdout)
	assert.Empty(t, r.stderr)
}

func TestHelp(t *testing.T) {
	t.Parallel()
	commands := []string{"backup", "restore", "list", "info", "verify", "status", "cancel", "delete", "expire", "stanza-create", "stanza-unlock", "agent", "version", "help"}
	global := []string{
		"-h, --help", "-C, --config", "-V, --log-level", "-N, --stanza",
		"-D, --sql-dsn", "-W, --sql-password", "-Q, --sql-dsn-encrypt", "-P, --spool-path",
		"-L, --spool-local-path", "-Z, --compress-type", "-X, --lock-path",
		"-T, --repo-type", "-R, --repo-path", "-F, --repo-retention-full",
		"-E, --repo-expire-auto", "-M, --mode", "-A, --data-path", "-B, --data-local-path",
		"-K, --stanza-key", "-H, --agent-address", "-O, --agent-port",
		"-S, --agent-ca-file", "-I, --agent-cert-file", "-Y, --agent-key-file",
	}
	backup := []string{"-d, --db", "-t, --type"}
	restore := []string{"-d, --db", "-s, --set", "-t, --target", "-f, --list-files"}

	tests := []struct {
		name string
		args []string
		want [][]string
	}{
		{"help", []string{"help"}, [][]string{commands, global}},
		{"flag", []string{"--help"}, [][]string{commands, global}},
		{"short flag", []string{"-h"}, [][]string{commands, global}},
		{"help backup", []string{"help", "backup"}, [][]string{global, backup}},
		{"backup flag", []string{"backup", "--help"}, [][]string{global, backup}},
		{"help restore", []string{"help", "restore"}, [][]string{global, restore}},
		{"restore short flag", []string{"restore", "-h"}, [][]string{global, restore}},
		{"help list", []string{"help", "list"}, [][]string{global, {"-d, --db", "-o, --output"}}},
		{"help info", []string{"help", "info"}, [][]string{global, {"<database>", "-o, --output"}}},
		{"help verify", []string{"help", "verify"}, [][]string{global, {"-d, --db", "-s, --set", "-o, --output"}}},
		{"help delete", []string{"help", "delete"}, [][]string{global, {"-d, --db", "-s, --set", "-c, --cascade"}}},
		{"help expire", []string{"help", "expire"}, [][]string{global, {"-d, --db", "-n, --dry-run"}}},
		{"help status", []string{"help", "status"}, [][]string{global, {"-o, --output"}}},
		{"help cancel", []string{"help", "cancel"}, [][]string{global}},
		{"help stanza-unlock", []string{"help", "stanza-unlock"}, [][]string{global, {"-f, --force", "-t, --timeout"}}},
		{"help agent", []string{"help", "agent"}, [][]string{global, {"-a, --tls-agent-address", "-p, --tls-agent-port",
			"-s, --tls-agent-ca-file", "-i, --tls-agent-cert-file", "-y, --tls-agent-key-file"}}},
		{"help stanza-create", []string{"help", "stanza-create"}, [][]string{global}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fbvault(t, tt.args...)
			assert.Equal(t, 0, r.code)
			assert.Empty(t, r.stderr)
			for _, group := range tt.want {
				for _, want := range group {
					assert.Contains(t, r.stdout, want)
				}
			}
		})
	}
}

func TestWrongCommandLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string // in standard error
	}{
		{"no command", nil, "expected one of"},
		{"unknown command", []string{"nosuch"}, "nosuch"},
		{"help of an unknown command", []string{"help", "nosuch"}, "nosuch"},
		{"unknown flag", []string{"version", "--nosuch"}, "--nosuch"},
		{"flag of another command", []string{"backup", "--db", "Sales", "--list-files"}, "--list-files"},
		{"backup without database", []string{"backup"}, "--db"},
		{"restore without database", []string{"restore"}, "--db"},
		{"info without database", []string{"info"}, "<database>"},
		{"info with a flag for the database", []string{"info", "--db", "Sales"}, "--db"},
		{"delete without backup", []string{"delete", "--db", "Sales"}, "--set"},
		{"wrong output", []string{"list", "--output", "xml"}, "--output"},
		{"wrong backup type", []string{"backup", "--db", "Sales", "--type", "weekly"}, "--type"},
		{"wrong log level", []string{"--log-level", "loud", "version"}, "--log-level"},
		{"wrong mode", []string{"--mode", "hot", "version"}, "--mode"},
		{"wrong compression", []string{"--compress-type", "rar", "version"}, "--compress-type"},
		{"wrong repository type", []string{"--repo-type", "ftp", "version"}, "--repo-type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fbvault(t, tt.args...)
			assert.Equal(t, 2, r.code)
			assert.Empty(t, r.stdout)
			assert.Contains(t, r.stderr, tt.want)
		})
	}
}

func TestLogLevel(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--log-level", "-V"} {
		t.Run(flag, func(t *testing.T) {
			r := fbvault(t, flag, "debug", "version")
			assert.Equal(t, 0, r.code)
			assert.Regexp(t, `^fbvault \S+\n$`, r.stdout)
			assert.Contains(t, r.stderr, "level=DEBUG")

			r = fbvault(t, flag, "info", "version")
			assert.Equal(t, 0, r.code)
			assert.Empty(t, r.stderr)
		})
	}
}
