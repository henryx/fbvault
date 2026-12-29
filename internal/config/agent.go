package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
)

// Endpoint is one side of the connection between the machine of the repository
// and an agent: the address of the agent, and the certificate files of this
// side.
type Endpoint struct {
	Address  string
	Port     int
	CAFile   string // the CA of the certificate of the other side
	CertFile string
	KeyFile  string
}

// logAttrs returns the settings to log, whose names start with prefix.
func (e *Endpoint) logAttrs(prefix string) []slog.Attr {
	return []slog.Attr{
		slog.String(prefix+"address", e.Address),
		slog.Int(prefix+"port", e.Port),
		slog.String(prefix+"ca-file", e.CAFile),
		slog.String(prefix+"cert-file", e.CertFile),
		slog.String(prefix+"key-file", e.KeyFile),
	}
}

// AgentConfig holds the settings of the command agent.
type AgentConfig struct {
	LogLevel slog.Level
	Listen   Endpoint
	Stanzas  map[string]*Config // those that the agent serves, by name; without the settings of a repository
}

// LogValue returns the settings to log, with only the names of the stanzas.
func (c *AgentConfig) LogValue() slog.Value {
	return slog.GroupValue(append(c.Listen.logAttrs("tls-agent-"),
		slog.Any("stanzas", slices.Sorted(maps.Keys(c.Stanzas))))...)
}

// LoadAgent reads the settings of the command agent. It serves the stanzas of
// the configuration file that have a stanza-key, and takes their settings from
// nowhere else.
func LoadAgent(ctx context.Context, src Sources) (*AgentConfig, error) {
	if err := CheckFlags(src.Flags); err != nil {
		return nil, err
	}
	for _, s := range settings() {
		if s.name == logLevel {
			continue
		}
		given := ""
		if _, ok := src.Flags[s.name]; ok {
			given = "--" + s.name
		} else if value, ok := src.LookupEnv(s.variable()); ok && value != "" && !s.fileOnly {
			given = s.variable()
		}
		if given != "" {
			return nil, fmt.Errorf("%s: the command agent serves all the stanzas of the configuration file, and takes their settings only from there", given)
		}
	}
	own := append(slices.DeleteFunc(settings(), func(s setting) bool { return s.name != logLevel }), agentSettings()...)
	given, err := flagsAndVariables(own, src)
	if err != nil {
		return nil, err
	}
	file, err := readFile(ctx, src.File)
	if err != nil {
		return nil, err
	}
	fromFile, stanzas, err := file.agent()
	if err != nil {
		return nil, file.wrap(err)
	}
	values := merge(own, given, fromFile)
	c := &AgentConfig{Stanzas: make(map[string]*Config)}
	if err := c.LogLevel.UnmarshalText([]byte(values[logLevel])); err != nil {
		return nil, fmt.Errorf("%s: %w", logLevel, err)
	}
	if c.Listen, err = buildEndpoint(values, "tls-agent-"); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(stanzas)) {
		if c.Stanzas[name], err = buildServed(name, values[logLevel], stanzas[name]); err != nil {
			return nil, file.wrap(fmt.Errorf("[stanza.%s] %w", name, err))
		}
	}
	// Last: a file of the machine of the repository has another error.
	if err := checkMissing(values, tlsAgentCAFile, tlsAgentCertFile, tlsAgentKeyFile); err != nil {
		return nil, err
	}
	return c, nil
}

// buildServed makes the Config of a stanza that an agent serves, of the values
// that the file has.
func buildServed(name, level string, values map[string]string) (*Config, error) {
	if err := checkStanza(name); err != nil {
		return nil, err
	}
	for _, s := range settings() {
		if _, ok := values[s.name]; ok && !s.served {
			return nil, fmt.Errorf("%s: it belongs on the machine of the repository, not in a stanza with a stanza-key that an agent serves", s.name)
		}
	}
	if err := checkMissing(values, sqlDSN, spoolPath); err != nil {
		return nil, err
	}
	values[stanza], values[logLevel] = name, level
	return build(values)
}

// checkSides checks that the settings of a stanza are those of the machine of
// the repository if it has an agent, and those of a stanza without one
// otherwise. given has where each setting comes from.
func checkSides(given map[string]string) error {
	_, hasAgent := given[agentAddress]
	for _, s := range settings() {
		from, ok := given[s.name]
		switch {
		case !ok:
		case hasAgent && s.served && s.name != stanzaKey:
			return fmt.Errorf("%s: with agent-address, it belongs in the configuration file of the agent", from)
		case !hasAgent && (s.name == stanzaKey || s.name == allowRestore || strings.HasPrefix(s.name, "agent-")):
			return fmt.Errorf("%s: it needs agent-address: the stanzas of an agent are used from the machine of the repository", from)
		}
	}
	return nil
}

// buildEndpoint makes an Endpoint of checked values, whose names start with
// prefix.
func buildEndpoint(values map[string]string, prefix string) (Endpoint, error) {
	port, err := strconv.Atoi(values[prefix+"port"])
	if err != nil {
		return Endpoint{}, fmt.Errorf("%sport: %w", prefix, err)
	}
	return Endpoint{
		Address: values[prefix+"address"], Port: port, CAFile: values[prefix+"ca-file"],
		CertFile: values[prefix+"cert-file"], KeyFile: values[prefix+"key-file"],
	}, nil
}

func checkHost(s string) error {
	if s == "" || (net.ParseIP(s) == nil && strings.ContainsAny(s, ":/@[] ")) {
		return fmt.Errorf("must be a host name or an address, without the port, not %q", s)
	}
	return nil
}

func checkPort(s string) error {
	if n, err := strconv.ParseUint(s, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("must be a port, from 1 to 65535, not %q", s)
	}
	return nil
}

const minKey = 32

// checkKey never tells the key.
func checkKey(s string) error {
	if len(s) < minKey {
		return errors.New("must have " + strconv.Itoa(minKey) + " characters or more")
	}
	return nil
}
