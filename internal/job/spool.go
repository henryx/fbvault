package job

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"fbvault/internal/config"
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
	if err := os.WriteFile(s.localPath(backup), checkPage(token), 0o660); err != nil {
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

// checkPage returns the smallest level 0 backup that nbackup restores: the
// header page of a database, with only the fields nbackup reads. It ends with
// token. The backup GUID is the entry of type 7 in the variable part of the
// page, which starts at 132 in Firebird 3 and at 128 in later versions; an
// entry of 4 bytes that nbackup skips makes one page right for both.
func checkPage(token string) []byte {
	const (
		pageSize     = 4096
		typeHeader   = 1      // pag_header
		stateStalled = 4      // the high byte of hdr_nbak_stalled: a copy made by nbackup
		odsVersion   = 0x800c // ODS 12, of Firebird 3
		entryGUID    = 7      // HDR_backup_guid
		entrySkipped = 0xff
		guidSize     = 16
		entries      = 128
		guidEntry    = entries + 4
		endOfEntries = guidEntry + 2 + guidSize
	)
	page := make([]byte, pageSize)
	page[0] = typeHeader
	binary.LittleEndian.PutUint16(page[16:], pageSize)
	binary.LittleEndian.PutUint16(page[18:], odsVersion)
	page[43] = stateStalled
	binary.LittleEndian.PutUint16(page[66:], endOfEntries)
	page[entries], page[entries+1] = entrySkipped, 2
	page[guidEntry], page[guidEntry+1] = entryGUID, guidSize
	copy(page[guidEntry+2:endOfEntries], token)
	copy(page[pageSize-len(token):], token)
	return page
}
