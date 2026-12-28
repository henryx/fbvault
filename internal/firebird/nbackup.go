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
		// backup and that of the one it is based on.
		return BackupHeader{
			Level:   int(binary.LittleEndian.Uint16(header[6:])),
			GUID:    formatGUID(header[8:24]),
			BasedOn: formatGUID(header[24:40]),
		}, nil
	}
	return readDatabaseHeader(header)
}

// readDatabaseHeader reads the header page of a database, with which a level 0
// backup starts. The GUID is an entry of the variable part of the page: each
// has its type, its length and its data.
func readDatabaseHeader(page []byte) (BackupHeader, error) {
	const (
		typeHeader = 1 // pag_header
		entryEnd   = 0 // HDR_end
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
	for i := start; i+2 <= len(page) && page[i] != entryEnd; {
		data := i + 2
		next := data + int(page[i+1])
		if page[i] == entryGUID && next-data == 16 && next <= len(page) {
			return BackupHeader{GUID: formatGUID(page[data:next])}, nil
		}
		i = next
	}
	return BackupHeader{}, errHeader
}

// formatGUID formats a GUID in the usual way, which RDB$BACKUP_HISTORY has too
// from Firebird 4.
func formatGUID(b []byte) string {
	return fmt.Sprintf("{%08X-%04X-%04X-%X-%X}", binary.LittleEndian.Uint32(b),
		binary.LittleEndian.Uint16(b[4:]), binary.LittleEndian.Uint16(b[6:]), b[8:10], b[10:16])
}
