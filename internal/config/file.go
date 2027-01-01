package config

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"

	"github.com/BurntSushi/toml"
)

// file is the content of the configuration file.
type file struct {
	name string
	top  map[string]any
}

// wrap adds the name of the file to an error.
func (f *file) wrap(err error) error {
	return fmt.Errorf("configuration file %s: %w", f.name, err)
}

// readFile reads the configuration file. Without a name it reads DefaultFile,
// which may be missing.
func readFile(ctx context.Context, name string) (*file, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read the configuration file: %w", err)
	}
	optional := name == ""
	if optional {
		name = DefaultFile
	}
	f := &file{name: name}
	data, err := os.ReadFile(name) //nolint:gosec // the user names the file
	if optional && errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the configuration file: %w", err)
	}
	if f.top, err = decode(string(data)); err != nil {
		return nil, f.wrap(err)
	}
	return f, nil
}

func decode(content string) (map[string]any, error) {
	var top map[string]any
	if _, err := toml.Decode(content, &top); err != nil {
		// The message of the parser may quote a password: keep only the line.
		var parseErr toml.ParseError
		if errors.As(err, &parseErr) {
			return nil, fmt.Errorf("line %d is not valid TOML", parseErr.Position.Line)
		}
		return nil, errors.New("not valid TOML")
	}
	return top, nil
}

// stanza returns the settings at the top level and in the tables of a stanza,
// by setting. It takes what it reads out of the file.
func (f *file) stanza(name string) (map[string]string, error) {
	_, stanzas, values, err := f.topLevel()
	if err != nil {
		return nil, err
	}
	// The tables of other stanzas are not checked, nor that of the agent.
	return values, collectStanza(values, stanzas, name)
}

// agent returns the settings at the top level and in the table of the agent, by
// setting, and those of each stanza that has a stanza-key. It takes what it
// reads out of the file.
func (f *file) agent() (map[string]string, map[string]map[string]string, error) {
	agent, stanzas, values, err := f.topLevel()
	if err != nil {
		return nil, nil, err
	}
	if err := collect(values, agent, "tls-agent", map[string]string{
		"address": tlsAgentAddress, "port": tlsAgentPort, "ca-file": tlsAgentCAFile,
		"cert-file": tlsAgentCertFile, "key-file": tlsAgentKeyFile,
	}); err != nil {
		return nil, nil, err
	}
	served := make(map[string]map[string]string)
	for _, name := range slices.Sorted(maps.Keys(stanzas)) {
		table, ok := stanzas[name].(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("stanza.%s must be a table", name)
		}
		if _, ok := table[stanzaKey]; !ok {
			continue
		}
		served[name] = make(map[string]string)
		if err := collectStanza(served[name], stanzas, name); err != nil {
			return nil, nil, err
		}
	}
	if len(served) == 0 {
		return nil, nil, errors.New("no stanza has a stanza-key, so there is nothing to serve")
	}
	return values, served, nil
}

// topLevel returns the tables of the agent and of the stanzas, and the settings
// at the top level.
func (f *file) topLevel() (agent, stanzas map[string]any, values map[string]string, err error) {
	if stanzas, err = subtable(f.top, "stanza", "stanza"); err != nil {
		return nil, nil, nil, err
	}
	if agent, err = subtable(f.top, "tls-agent", "tls-agent"); err != nil {
		return nil, nil, nil, err
	}
	values = make(map[string]string)
	return agent, stanzas, values, collect(values, f.top, "", map[string]string{logLevel: logLevel})
}

// collectStanza adds the values of the tables of a stanza to values.
func collectStanza(values map[string]string, stanzas map[string]any, name string) error {
	path := "stanza." + name
	table, err := subtable(stanzas, name, path)
	if err != nil {
		return err
	}
	repo, err := subtable(table, "repo", path+".repo")
	if err != nil {
		return err
	}
	agent, err := subtable(table, "agent", path+".agent")
	if err != nil {
		return err
	}
	if err := collect(values, table, path, map[string]string{
		sqlDSN: sqlDSN, sqlPassword: sqlPassword, sqlDSNEncrypt: sqlDSNEncrypt, spoolPath: spoolPath,
		spoolLocalPath: spoolLocalPath, mode: mode, dataPath: dataPath,
		dataLocalPath: dataLocalPath, compressType: compressType, lockPath: lockPath,
		stanzaKey: stanzaKey, allowRestore: allowRestore,
	}); err != nil {
		return err
	}
	if err := collect(values, repo, path+".repo", map[string]string{
		"type": repoType, "path": repoPath, "retention-full": retentionFull, "expire-auto": expireAuto,
		"s3-bucket": s3Bucket, "s3-endpoint": s3Endpoint, "s3-region": s3Region, "s3-uri-style": s3URIStyle,
		"s3-key": s3Key, "s3-key-secret": s3KeySecret, "s3-ca-file": s3CAFile, "s3-verify-tls": s3VerifyTLS,
		"sftp-host": sftpHost, "sftp-port": sftpPort, "sftp-user": sftpUser, "sftp-private-key-file": sftpKeyFile,
		"sftp-private-key-passphrase": sftpPassphrase, "sftp-known-hosts-file": sftpKnownHosts,
	}); err != nil {
		return err
	}
	return collect(values, agent, path+".agent", map[string]string{
		"address": agentAddress, "port": agentPort, "ca-file": agentCAFile,
		"cert-file": agentCertFile, "key-file": agentKeyFile,
	})
}

// subtable removes the table called name from parent and returns it, or nil if
// there is none. path is its full name, for errors.
func subtable(parent map[string]any, name, path string) (map[string]any, error) {
	value, ok := parent[name]
	if !ok {
		return nil, nil
	}
	table, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a table", path)
	}
	delete(parent, name)
	return table, nil
}

// collect adds the values of a table to values. known has the setting of each
// name the table may have; path is the full name of the table, for errors.
func collect(values map[string]string, table map[string]any, path string, known map[string]string) error {
	in := ""
	if path != "" {
		in = "[" + path + "] "
	}
	all := allSettings()
	for _, name := range slices.Sorted(maps.Keys(table)) {
		settingName, ok := known[name]
		if !ok {
			return fmt.Errorf("%sunknown name %q", in, name)
		}
		s := all[slices.IndexFunc(all, func(s setting) bool { return s.name == settingName })]
		value, ok := table[name].(string)
		if s.number {
			var n int64
			if n, ok = table[name].(int64); !ok {
				return fmt.Errorf("%s%s: must be a number", in, name)
			}
			value = strconv.FormatInt(n, 10)
		}
		if s.boolean {
			var b bool
			if b, ok = table[name].(bool); !ok {
				return fmt.Errorf("%s%s: must be true or false, without quotes", in, name)
			}
			value = strconv.FormatBool(b)
		}
		if !ok {
			return fmt.Errorf("%s%s: must be a string", in, name)
		}
		if err := s.validate(value); err != nil {
			return fmt.Errorf("%s%s: %w", in, name, err)
		}
		values[settingName] = value
	}
	return nil
}
