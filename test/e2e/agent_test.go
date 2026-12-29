//go:build e2e

package e2e

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	stanzaKey = "s3cret-0123456789-0123456789-0123456789"

	// Of the machine of the repository.
	repositoryConfig = `log-level = "debug"

[stanza.sales]
stanza-key = "` + stanzaKey + `"

[stanza.sales.agent]
address = "file.example.com"
port = 8051
ca-file = "/file/ca.crt"
cert-file = "/file/repository.crt"
key-file = "/file/repository.key"

[stanza.sales.repo]
path = "/file/repo"
`
	// Of the machine of Firebird.
	agentConfig = `log-level = "debug"

[tls-agent]
address = "192.0.2.1"
port = 8051
ca-file = "/file/ca.crt"
cert-file = "/file/sales.crt"
key-file = "/file/sales.key"

[stanza.sales]
stanza-key = "` + stanzaKey + `"
sql-dsn = "backup@localhost"
sql-password = "s3cret"
spool-path = "/file/spool"
allow-restore = true

[stanza.local]
sql-dsn = "backup@localhost"
mode = "logical"
`
	notYet = "not available yet"
)

type agentSetting struct{ name, short, flag, env, file string }

// testAgentPrecedence checks that each setting comes from the flag, then the
// variable and the file. Those of a command follow it.
func testAgentPrecedence(t *testing.T, tests []agentSetting, args ...string) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := []string{"FBVAULT_" + strings.ToUpper(strings.ReplaceAll(tt.name, "-", "_")) + "=" + tt.env}
			logged(t, fbvault(t, args...), tt.name, tt.file)
			logged(t, fbvaultEnv(t, env, args...), tt.name, tt.env)
			logged(t, fbvaultEnv(t, env, append(args, "--"+tt.name, tt.flag)...), tt.name, tt.flag)
			logged(t, fbvaultEnv(t, env, append(args, tt.short, tt.flag)...), tt.name, tt.flag)
		})
	}
}

func TestAgentAddressPrecedence(t *testing.T) {
	testAgentPrecedence(t, []agentSetting{
		{"agent-address", "-H", "flag.example.com", "env.example.com", "file.example.com"},
		{"agent-port", "-O", "8053", "8052", "8051"},
		{"agent-ca-file", "-S", "/flag/ca", "/env/ca", "/file/ca.crt"},
		{"agent-cert-file", "-I", "/flag/crt", "/env/crt", "/file/repository.crt"},
		{"agent-key-file", "-Y", "/flag/key", "/env/key", "/file/repository.key"},
	}, "-C", writeConfig(t, repositoryConfig), "-N", "sales", "backup", "--db", "Sales")
}

func TestTLSAgentPrecedence(t *testing.T) {
	testAgentPrecedence(t, []agentSetting{
		{"tls-agent-address", "-a", "flag.example.com", "env.example.com", "192.0.2.1"},
		{"tls-agent-port", "-p", "8053", "8052", "8051"},
		{"tls-agent-ca-file", "-s", "/flag/ca", "/env/ca", "/file/ca.crt"},
		{"tls-agent-cert-file", "-i", "/flag/crt", "/env/crt", "/file/sales.crt"},
		{"tls-agent-key-file", "-y", "/flag/key", "/env/key", "/file/sales.key"},
	}, "-C", writeConfig(t, agentConfig), "agent")
}

func TestAgentDefaults(t *testing.T) {
	r := fbvault(t, "-C", writeConfig(t, strings.Replace(repositoryConfig, "port = 8051\n", "", 1)), "-N", "sales", "info", "Sales")
	logged(t, r, "agent-port", "8050")
	r = fbvault(t, "-C", writeConfig(t, strings.Replace(agentConfig, "address = \"192.0.2.1\"\nport = 8051\n", "", 1)), "agent")
	logged(t, r, "tls-agent-address", "localhost")
	logged(t, r, "tls-agent-port", "8050")
	logged(t, r, "stanzas", "[sales]")
}

func TestStanzaKeyIsHidden(t *testing.T) {
	config := writeConfig(t, strings.Replace(repositoryConfig, "stanza-key = \""+stanzaKey+"\"\n", "", 1))
	for _, r := range []result{
		fbvault(t, "-C", config, "-N", "sales", "-K", stanzaKey, "backup", "--db", "Sales"),
		fbvaultEnv(t, []string{"FBVAULT_STANZA_KEY=" + stanzaKey}, "-C", config, "-N", "sales", "backup", "--db", "Sales"),
		fbvault(t, "-C", writeConfig(t, agentConfig), "agent"),
	} {
		assert.Equal(t, 1, r.code, r.stderr)
		assert.Contains(t, r.stderr, "level=DEBUG")
		assert.NotContains(t, r.stderr, password)
	}
	r := fbvault(t, "-C", config, "-N", "sales", "-K", "s3cret-short", "backup", "--db", "Sales")
	assert.Equal(t, 2, r.code)
	assert.Contains(t, r.stderr, "--stanza-key")
	assert.NotContains(t, r.stderr, password)
}

// Until there is one.
func TestAgentNotAvailable(t *testing.T) {
	config := writeConfig(t, repositoryConfig)
	for _, command := range [][]string{
		{"backup", "--db", "Sales"}, {"restore", "--db", "Sales"}, {"info", "Sales"}, {"stanza-create"}, {"stanza-unlock"},
	} {
		r := fbvault(t, append([]string{"-C", config, "-N", "sales", "-R", t.TempDir()}, command...)...)
		assert.Equal(t, 1, r.code, command)
		assert.Contains(t, r.stderr, notYet, command)
	}
	r := fbvault(t, "-C", writeConfig(t, agentConfig), "agent")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, notYet)
}

// The commands that use only the repository need no other setting.
func TestRequiredSettings(t *testing.T) {
	onlyStanza := [][]string{
		{"list"}, {"verify"}, {"status"}, {"cancel"}, {"delete", "--db", "Sales", "--set", "x"}, {"expire", "-F", "1"},
		{"restore", "--db", "Sales", "--list-files"},
	}
	for _, command := range onlyStanza {
		args := append([]string{"-C", writeConfig(t, ""), "-R", t.TempDir()}, command...)
		r := fbvault(t, append(args, "-N", "fb01")...)
		assert.Equal(t, 1, r.code, "%s: %s", command, r.stderr)
		assert.Contains(t, r.stderr, "stanza-create", command)
		// An agent changes nothing.
		r = fbvault(t, append(args, "-N", "fb01", "-H", "sales.example.com")...)
		assert.Equal(t, 1, r.code, "%s: %s", command, r.stderr)
		r = fbvault(t, args...)
		assert.Equal(t, 2, r.code, command)
		assert.Contains(t, r.stderr, "stanza", command)
	}
	config := writeConfig(t, "")
	r := fbvault(t, "-C", config, "-N", "fb01", "info", "Sales")
	assert.Equal(t, 2, r.code)
	assert.Contains(t, r.stderr, "sql-dsn")
	assert.NotContains(t, r.stderr, "spool-path")
	for _, command := range [][]string{{"backup", "--db", "Sales"}, {"restore", "--db", "Sales"}, {"stanza-create"}, {"stanza-unlock"}} {
		r := fbvault(t, append([]string{"-C", config, "-N", "fb01"}, command...)...)
		assert.Equal(t, 2, r.code, command)
		assert.Contains(t, r.stderr, "sql-dsn, spool-path", command)
		r = fbvault(t, append([]string{"-C", config, "-N", "fb01", "-H", "sales.example.com"}, command...)...)
		assert.Equal(t, 2, r.code, command)
		assert.Contains(t, r.stderr, "stanza-key, agent-ca-file, agent-cert-file, agent-key-file", command)
	}
}

// Each setting belongs on one of the two machines.
func TestSettingsOnTheWrongSide(t *testing.T) {
	const other = "\n[stanza.other]\nsql-dsn = \"u@h\"\nspool-path = \"/s\"\n"
	repository, agent := []string{"-N", "sales", "list"}, []string{"agent"}
	tests := []struct {
		name, config string
		env, args    []string
		want         []string
	}{
		{"server of an agent", repositoryConfig, nil, append([]string{"-D", "u@h"}, repository...), []string{"--sql-dsn", "agent-address"}},
		{"password of an agent", repositoryConfig, []string{"FBVAULT_SQL_PASSWORD=s3cret"}, repository, []string{"FBVAULT_SQL_PASSWORD", "agent-address"}},
		{"spool folder of an agent", strings.Replace(repositoryConfig, "\n[stanza.sales.agent]", "spool-path = \"/s\"\n[stanza.sales.agent]", 1), nil, repository, []string{"spool-path", "agent-address"}},
		{"allow-restore on the repository machine", strings.Replace(repositoryConfig, "\n[stanza.sales.agent]", "allow-restore = true\n[stanza.sales.agent]", 1), nil, repository, []string{"allow-restore"}},
		{"local command on the stanza of an agent", agentConfig, nil, repository, []string{"stanza-key", "agent-address"}},
		{"agent-port alone", other, nil, []string{"-N", "other", "-O", "8050", "list"}, []string{"--agent-port", "agent-address"}},
		{"agent with a stanza", agentConfig, nil, append([]string{"-N", "sales"}, agent...), []string{"--stanza"}},
		{"agent with a password", agentConfig, []string{"FBVAULT_SQL_PASSWORD=s3cret"}, agent, []string{"FBVAULT_SQL_PASSWORD"}},
		{"agent with a mode", agentConfig + "[stanza.b]\nstanza-key = \"" + stanzaKey + "\"\nsql-dsn = \"u@h\"\nspool-path = \"/s\"\nmode = \"logical\"\n", nil, agent, []string{"stanza.b", "mode"}},
		{"agent with a repository", agentConfig + "[stanza.sales.repo]\npath = \"/r\"\n", nil, agent, []string{"stanza.sales", "repo-path"}},
		{"agent of an agent", strings.Replace(repositoryConfig, "\n[stanza.sales.repo]\npath = \"/file/repo\"\n", "", 1), nil, agent, []string{"stanza.sales", "agent-address"}},
		{"agent without keys", "[tls-agent]\nca-file = \"/a\"\ncert-file = \"/b\"\nkey-file = \"/c\"\n" + other, nil, agent, []string{"stanza-key"}},
		{"agent without certificates", "[stanza.b]\nstanza-key = \"" + stanzaKey + "\"\nsql-dsn = \"u@h\"\nspool-path = \"/s\"\n", nil, agent, []string{"tls-agent-ca-file, tls-agent-cert-file, tls-agent-key-file"}},
		{"stanza of an agent without a server", strings.Replace(agentConfig, "sql-dsn = \"backup@localhost\"\nsql-password", "sql-password", 1), nil, agent, []string{"stanza.sales", "sql-dsn"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fbvaultEnv(t, tt.env, append([]string{"-C", writeConfig(t, tt.config)}, tt.args...)...)
			assert.Equal(t, 2, r.code, r.stderr)
			for _, want := range tt.want {
				assert.Contains(t, r.stderr, want)
			}
			assert.NotContains(t, r.stderr, password)
		})
	}
}
