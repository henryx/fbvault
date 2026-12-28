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

// readFile returns the settings that the configuration file has at the top
// level and in the tables of a stanza, by setting. Without a file name it reads
// DefaultFile, which may be missing.
func readFile(ctx context.Context, file, stanzaName string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read the configuration file: %w", err)
	}
	optional := file == ""
	if optional {
		file = DefaultFile
	}
	data, err := os.ReadFile(file) //nolint:gosec // the user names the file
	if optional && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the configuration file: %w", err)
	}
	values, err := parseFile(string(data), stanzaName)
	if err != nil {
		return nil, fmt.Errorf("configuration file %s: %w", file, err)
	}
	return values, nil
}

// parseFile is readFile for the content of a file.
func parseFile(content, stanzaName string) (map[string]string, error) {
	var top map[string]any
	if _, err := toml.Decode(content, &top); err != nil {
		// The message of the parser may quote a password: keep only the line.
		var parseErr toml.ParseError
		if errors.As(err, &parseErr) {
			return nil, fmt.Errorf("line %d is not valid TOML", parseErr.Position.Line)
		}
		return nil, errors.New("not valid TOML")
	}

	values := make(map[string]string)
	stanzas, err := subtable(top, "stanza", "stanza")
	if err != nil {
		return nil, err
	}
	if err := collect(values, top, "", map[string]string{logLevel: logLevel}); err != nil {
		return nil, err
	}

	// The tables of other stanzas are not checked.
	path := "stanza." + stanzaName
	table, err := subtable(stanzas, stanzaName, path)
	if err != nil {
		return nil, err
	}
	repo, err := subtable(table, "repo", path+".repo")
	if err != nil {
		return nil, err
	}
	if err := collect(values, table, path, map[string]string{
		sqlDSN: sqlDSN, sqlPassword: sqlPassword, spoolPath: spoolPath,
		spoolLocalPath: spoolLocalPath, mode: mode, dataPath: dataPath,
		dataLocalPath: dataLocalPath, compressType: compressType, lockPath: lockPath,
	}); err != nil {
		return nil, err
	}
	if err := collect(values, repo, path+".repo", map[string]string{"type": repoType, "path": repoPath, "retention-full": retentionFull, "expire-auto": expireAuto}); err != nil {
		return nil, err
	}
	return values, nil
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
	all := settings()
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
