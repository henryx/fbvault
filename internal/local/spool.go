package local

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

// spool is the folder that the Firebird server and FBVault share.
type spool struct {
	server string // its path on the server
	local  string // its path here
	prefix string // of the files of the stanza: other stanzas may use the folder
}

func newSpool(cfg *config.Config) spool {
	return spool{server: cfg.SpoolPath, local: cfg.SpoolLocalPath, prefix: "fbvault-" + cfg.Stanza + "-"}
}

// serverPath returns the path of a file on the server, which may run on
// Windows.
func (s spool) serverPath(name string) string {
	separator := "/"
	if strings.Contains(s.server, `\`) && !strings.Contains(s.server, "/") {
		separator = `\`
	}
	return strings.TrimSuffix(s.server, separator) + separator + name
}

func (s spool) localPath(name string) string {
	return filepath.Join(s.local, name)
}

// newName returns the name of a new file, with an extension.
func (s spool) newName(extension string) string {
	return s.prefix + rand.Text() + extension
}

// remove deletes a file, if it exists.
func (s spool) remove(name string) error {
	if err := os.Remove(s.localPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete from the spool folder (spool-local-path): %w", err)
	}
	return nil
}

// readError returns the error of reading what, a file that the server wrote. The
// server creates its files for its own user and group, so if permission is
// denied the error says how to give it.
func (s spool) readError(what string, err error) error {
	err = fmt.Errorf("read %s in the spool folder (spool-local-path): %w", what, err)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	uid := os.Getuid()
	return fmt.Errorf("%w: give the user that runs fbvault access to the files created there: setfacl -m u:%d:rwx -m d:u:%d:rwx '%s'",
		err, uid, uid, s.local)
}

// check checks that the server and FBVault can read and write each other's
// files, and that FBVault can delete them. It does what a restore does: FBVault
// writes a backup, of one page, and the server restores it. This needs no
// database and no privilege on the server.
func (s spool) check(ctx context.Context, server Server) (err error) {
	token := rand.Text()
	backup, database := s.newName(".nbk"), s.newName(".fdb")
	defer func() { err = errors.Join(err, s.remove(backup), s.remove(database)) }()

	//nolint:gosec // the server, another user, may read it as a member of the group
	if err := os.WriteFile(s.localPath(backup), firebird.SmallestBackup(token), 0o660); err != nil {
		return fmt.Errorf("write to the spool folder (spool-local-path): %w", err)
	}
	if err := server.Restore(ctx, s.serverPath(database), s.serverPath(backup)); err != nil {
		return fmt.Errorf("the server can't use the spool folder: check that spool-path (%s) and spool-local-path (%s) are the same folder, and its permissions: %w",
			s.server, s.local, err)
	}
	data, err := os.ReadFile(s.localPath(database))
	if err != nil {
		return s.readError("a file of the server", err)
	}
	if !bytes.HasSuffix(data, []byte(token)) {
		return errors.New("the server wrote a wrong file to the spool folder")
	}
	return nil
}

// clean deletes the files that a command of the stanza left in the spool folder
// because it was killed. The caller must have the lock of the stanza.
func (s spool) clean(logger *slog.Logger) error {
	entries, err := os.ReadDir(s.local)
	if err != nil {
		return fmt.Errorf("read the spool folder (spool-local-path): %w", err)
	}
	for _, entry := range entries {
		token, ok := strings.CutPrefix(entry.Name(), s.prefix)
		// The name of another stanza may start with that of this one.
		if !ok || strings.Contains(token, "-") {
			continue
		}
		logger.Warn("deleting a file left in the spool folder", "file", entry.Name())
		if err := s.remove(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}
