package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	key1 = "s3cret-1-0123456789-0123456789-0123456789"
	key2 = "s3cret-2-0123456789-0123456789-0123456789"
)

const agentFile = `log-level = "warn"
[tls-agent]
ca-file = "/ca"
cert-file = "/cert"
key-file = "/key"
[stanza.sales]
stanza-key = "` + key1 + `"
sql-dsn = "backup@localhost"
sql-password = "s3cret"
sql-dsn-encrypt = "required"
spool-path = "/spool"
allow-restore = true
[stanza.hr]
stanza-key = "` + key2 + `"
sql-dsn = "backup@hr:3051"
spool-path = "/server"
spool-local-path = "/local"
data-path = "/data"
[stanza.local]
nosuch = 1
`

func TestLoadAgent(t *testing.T) {
	c, err := LoadAgent(t.Context(), Sources{File: write(t, agentFile), LookupEnv: noEnv})
	require.NoError(t, err)
	assert.Equal(t, &AgentConfig{
		LogLevel: slog.LevelWarn,
		Listen:   Endpoint{Address: "localhost", Port: 8050, CAFile: "/ca", CertFile: "/cert", KeyFile: "/key"},
		Stanzas: map[string]*Config{
			"sales": {
				LogLevel: slog.LevelWarn, Stanza: "sales", StanzaKey: key1, AllowRestore: true,
				SQLDSN: DSN{"backup", "localhost", 3050}, SQLPassword: "s3cret", SQLDSNEncrypt: EncryptionRequired,
				SpoolPath: "/spool", SpoolLocalPath: "/spool",
			},
			"hr": {
				LogLevel: slog.LevelWarn, Stanza: "hr", StanzaKey: key2, SQLDSN: DSN{"backup", "hr", 3051},
				SpoolPath: "/server", SpoolLocalPath: "/local", DataPath: "/data", DataLocalPath: "/data",
			},
		},
	}, c)

	var out bytes.Buffer
	slog.New(slog.NewTextHandler(&out, nil)).Info("test", "settings", c)
	fmt.Fprintf(&out, "%+v %#v", *c, *c.Stanzas["sales"])
	assert.NotContains(t, out.String(), "s3cret")
	assert.Contains(t, out.String(), "hr sales")
}

func TestLoadAgentOfStanza(t *testing.T) {
	c, err := Load(t.Context(), Sources{File: write(t, ""), LookupEnv: noEnv, Flags: map[string]string{
		"stanza": "sales", "stanza-key": key1, "agent-address": "2001:db8::1",
		"agent-ca-file": "/ca", "agent-cert-file": "/cert", "agent-key-file": "/key",
	}}, UsesFiles)
	require.NoError(t, err)
	assert.Equal(t, Secret(key1), c.StanzaKey)
	assert.Equal(t, &Endpoint{Address: "2001:db8::1", Port: 8050, CAFile: "/ca", CertFile: "/cert", KeyFile: "/key"}, c.Agent)
}

func TestAgentValues(t *testing.T) {
	for _, s := range []string{"localhost", "sales.example.com", "192.0.2.1", "2001:db8::1"} {
		require.NoError(t, checkHost(s), s)
	}
	for _, s := range []string{"", "h:8050", "[2001:db8::1]", "https://h", "u@h", "a b"} {
		require.Error(t, checkHost(s), s)
	}
	for _, s := range []string{"1", "8050", "65535"} {
		require.NoError(t, checkPort(s), s)
	}
	for _, s := range []string{"", "0", "-1", "65536", "x"} {
		require.Error(t, checkPort(s), s)
	}
	require.NoError(t, checkKey(strings.Repeat("k", 32)))
	err := checkKey(strings.Repeat("k", 31))
	require.ErrorContains(t, err, "32")
	assert.NotContains(t, err.Error(), "kkk")
}
