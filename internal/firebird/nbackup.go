package firebird

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// BackupHeader is what the header of a file made by nbackup tells.
type BackupHeader struct {
	Level   int
	GUID    string // of the backup, in the usual format
	BasedOn string // GUID of the backup of the level below; empty at level 0
	// MoreFiles tells that the database has more than one file. nbackup copies
	// only the first one, so the backup is incomplete.
	MoreFiles bool
	// Locked tells, at level 0, that the file is a copy of a locked database, or
	// that database itself.
	Locked bool
}

// File is an open file of the Firebird side of a stanza: a backup that the
// server made, or a database.
type File interface {
	// Name returns the path of the file, for errors.
	Name() string
	// Header reads the header of a backup of nbackup, or of a database. It
	// doesn't change what Read returns.
	Header() (BackupHeader, error)
	io.ReadCloser
}

var errHeader = errors.New("not a file of nbackup")

// ReadBackupHeader reads the header of a file made by nbackup.
func ReadBackupHeader(r io.ReaderAt) (BackupHeader, error) {
	header := make([]byte, 1024) // a page has 4096 or more
	if _, err := r.ReadAt(header, 0); err != nil {
		if errors.Is(err, io.EOF) {
			return BackupHeader{}, errHeader
		}
		return BackupHeader{}, fmt.Errorf("read the header of a backup: %w", err)
	}
	if bytes.HasPrefix(header, []byte("NBAK")) {
		// The signature, version and level (2 bytes each), the GUID of the
		// backup, that of the one it is based on, and the size of a page.
		h := BackupHeader{
			Level:   int(binary.LittleEndian.Uint16(header[6:])),
			GUID:    formatGUID(header[8:24]),
			BasedOn: formatGUID(header[24:40]),
		}
		// The changed pages start at the second one, with the header page of
		// the database: each backup changes it.
		page := make([]byte, len(header))
		pageSize := int64(binary.LittleEndian.Uint32(header[40:]))
		if _, err := r.ReadAt(page, pageSize); err != nil && !errors.Is(err, io.EOF) {
			return BackupHeader{}, fmt.Errorf("read the first page of a backup: %w", err)
		}
		if database, err := readDatabaseHeader(page); err == nil {
			h.MoreFiles = database.MoreFiles
		}
		return h, nil
	}
	return readDatabaseHeader(header)
}

// readDatabaseHeader reads the header page of a database, with which a level 0
// backup starts. The GUID and the name of the second file are entries of the
// variable part of the page: each has its type, its length and its data.
func readDatabaseHeader(page []byte) (BackupHeader, error) {
	const (
		typeHeader = 1 // pag_header
		entryEnd   = 0 // HDR_end
		entryFile  = 2 // HDR_file
		entryGUID  = 7 // HDR_backup_guid
	)
	if page[0] != typeHeader {
		return BackupHeader{}, errHeader
	}
	var start int
	switch ods := binary.LittleEndian.Uint16(page[18:]) &^ 0x8000; ods {
	case 12: // Firebird 3
		start = 132
	case 13: // Firebird 4 and 5
		start = 128
	default:
		return BackupHeader{}, fmt.Errorf("the on-disk structure %d of the database is not supported", ods)
	}
	// hdr_flags: the state of the backup is 0x0c00, and stalled is 0x0400.
	h := BackupHeader{Locked: page[43]&0x0c == 0x04}
	for i := start; i+2 <= len(page) && page[i] != entryEnd; {
		data := i + 2
		next := data + int(page[i+1])
		switch {
		case page[i] == entryFile:
			h.MoreFiles = true
		case page[i] == entryGUID && next-data == 16 && next <= len(page):
			h.GUID = formatGUID(page[data:next])
		}
		i = next
	}
	if h.GUID == "" {
		return BackupHeader{}, errHeader
	}
	return h, nil
}

// formatGUID formats a GUID in the usual way, which RDB$BACKUP_HISTORY has too
// from Firebird 4.
func formatGUID(b []byte) string {
	return fmt.Sprintf("{%08X-%04X-%04X-%X-%X}", binary.LittleEndian.Uint32(b),
		binary.LittleEndian.Uint16(b[4:]), binary.LittleEndian.Uint16(b[6:]), b[8:10], b[10:16])
}

// SmallestBackup returns the smallest level 0 backup that nbackup restores: the
// header page of a database, with only the fields nbackup reads. It ends with
// token. The backup GUID is the entry of type 7 in the variable part of the
// page, which starts at 132 in Firebird 3 and at 128 in later versions; an
// entry of 4 bytes that nbackup skips makes one page right for both.
func SmallestBackup(token string) []byte {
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
