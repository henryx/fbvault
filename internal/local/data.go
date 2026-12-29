package local

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"fbvault/internal/config"
)

// openData opens the file of a database, given its path on the server.
func openData(cfg *config.Config, serverPath string) (*os.File, error) {
	path, err := localDataPath(cfg, serverPath)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path) //nolint:gosec // the file of the database
	if err == nil {
		return file, nil
	}
	err = fmt.Errorf("read the file of the database (data-local-path): %w", err)
	switch {
	case errors.Is(err, fs.ErrPermission):
		uid := os.Getuid()
		return nil, fmt.Errorf("%w: give the user that runs fbvault access to the folder: setfacl -R -m u:%d:rX -m d:u:%d:rX '%s'",
			err, uid, uid, filepath.Dir(path))
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w: the server has it at %s: set data-path and data-local-path if FBVault sees that folder at another path", err, serverPath)
	default:
		return nil, err
	}
}

// localDataPath returns the path, as FBVault sees it, of a file of the server,
// which may run on Windows.
func localDataPath(cfg *config.Config, serverPath string) (string, error) {
	if cfg.DataPath == "" {
		return serverPath, nil
	}
	rest, ok := strings.CutPrefix(serverPath, strings.TrimRight(cfg.DataPath, `/\`))
	if !ok || rest == "" || !strings.ContainsRune(`/\`, rune(rest[0])) {
		return "", fmt.Errorf("the file of the database, %s, is not in data-path (%s)", serverPath, cfg.DataPath)
	}
	if rest[0] == '\\' {
		rest = strings.ReplaceAll(rest, `\`, "/")
	}
	return filepath.Join(cfg.DataLocalPath, rest), nil
}
