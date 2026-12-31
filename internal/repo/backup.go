package repo

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"fbvault/internal/storage"
)

// The modes of a backup, as the setting mode has them.
const (
	Physical = "physical" // nbackup
	Logical  = "logical"  // gbak
	Archive  = "archive"  // a copy of the file of the database
)

// The types of a backup, as the flag --type has them. Only a physical one can
// be other than Full.
const (
	Full = "full"
	Diff = "diff"
	Incr = "incr"
)

const (
	infoFile   = "backup.json"
	timeFormat = "20060102-150405"
)

// Backup describes a backup in the repository.
type Backup struct {
	ID       string    `json:"id"`
	Mode     string    `json:"mode"`
	Type     string    `json:"type"`
	Database string    `json:"database"`           // as the user named it
	BasedOn  string    `json:"based-on,omitempty"` // the ID of the backup just before it in its chain
	GUID     string    `json:"guid,omitempty"`     // that Firebird gave it; not for a logical one
	Server   string    `json:"server"`             // version of the server
	Start    time.Time `json:"start"`
	Stop     time.Time `json:"stop"`
	storage.File
}

// NewID returns the ID of a backup of a mode and type that starts at a time.
// full is the ID of the full backup of its chain, which a full one doesn't have.
func NewID(mode, backupType string, start time.Time, full string) string {
	stamp := start.UTC().Format(timeFormat)
	switch mode {
	case Logical:
		return stamp + "L"
	case Archive:
		return stamp + "A"
	}
	switch backupType {
	case Diff:
		return full + "_" + stamp + "D"
	case Incr:
		return full + "_" + stamp + "I"
	default:
		return stamp + "F"
	}
}

// dataFile returns the name of the data of a backup, before its compression.
func (b Backup) dataFile() string {
	switch b.Mode {
	case Logical:
		return "database.fbk"
	case Archive:
		return "database.fdb"
	default:
		return "database.nbk"
	}
}

// StanzaExists tells whether stanza-create created a stanza.
func (r *Repo) StanzaExists(ctx context.Context, stanza string) (bool, error) {
	exists, err := r.store.folderExists(ctx, stanzaFolder(stanza))
	if err != nil {
		return false, fmt.Errorf("find the stanza in the repository: %w", err)
	}
	return exists, nil
}

// BackupExists tells whether a backup is in the repository, damaged or not.
func (r *Repo) BackupExists(ctx context.Context, stanza string, b Backup) (bool, error) {
	exists, err := r.store.backupExists(ctx, databaseFolder(stanza, b.Database), b.ID)
	if err != nil {
		return false, fmt.Errorf("find the backup %s in the repository: %w", b.ID, err)
	}
	return exists, nil
}

// AllBackups returns the backups of all the databases of a stanza. Those of a
// database are together, by start time. If some are damaged, it returns the
// others with a DamagedError.
func (r *Repo) AllBackups(ctx context.Context, stanza string) ([]Backup, error) {
	_, folders, err := r.store.list(ctx, stanzaFolder(stanza))
	if err != nil {
		return nil, fmt.Errorf("list the databases: %w", err)
	}
	var all []Backup
	var damaged []Damaged
	for _, folder := range folders {
		backups, err := r.readBackups(ctx, path.Join(stanzaFolder(stanza), folder))
		files := DamagedIn(err)
		if err != nil && files == nil {
			return nil, err
		}
		all = append(all, backups...)
		damaged = append(damaged, files...)
	}
	return all, damagedError(damaged)
}

// Backups returns the backups of a database, by start time. If some are
// damaged, it returns the others with a DamagedError.
func (r *Repo) Backups(ctx context.Context, stanza, database string) ([]Backup, error) {
	return r.readBackups(ctx, databaseFolder(stanza, database))
}

// readBackups returns the backups in the folder of a database, which may be
// missing. If some are damaged, it returns the others with a DamagedError.
func (r *Repo) readBackups(ctx context.Context, folder string) ([]Backup, error) {
	found, err := r.store.descriptions(ctx, folder)
	if err != nil {
		return nil, fmt.Errorf("list the backups: %w", err)
	}
	var backups []Backup
	var damaged []Damaged
	for _, d := range found {
		var b Backup
		err := d.err
		if err == nil {
			err = json.Unmarshal(d.data, &b)
		}
		if err == nil && b.ID != d.id {
			err = fmt.Errorf("it is of the backup %q", b.ID)
		}
		if err != nil {
			damaged = append(damaged, r.damagedBackup(folder, d.id, err))
			continue
		}
		if b.Mode == "" {
			b.Mode = Physical // made before the other modes existed
		}
		backups = append(backups, b)
	}
	slices.SortFunc(backups, func(a, b Backup) int {
		return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.ID, b.ID))
	})
	return backups, damagedError(damaged)
}

// Add stores a backup, whose data is src, and returns it with its file and stop
// time. The backup appears in the repository only when it is complete. The
// caller must have the lock of the stanza.
func (r *Repo) Add(ctx context.Context, stanza string, b Backup, compressType string, src io.Reader) (Backup, error) {
	return r.AddIf(ctx, stanza, b, compressType, src, func() error { return nil })
}

// AddIf is Add for data that may turn out not to be good: check tells it after
// all of src has been read. If it returns an error, AddIf stores nothing.
func (r *Repo) AddIf(ctx context.Context, stanza string, b Backup, compressType string, src io.Reader, check func() error) (Backup, error) {
	var checkErr error
	err := r.store.add(ctx, databaseFolder(stanza, b.Database), &b, compressType, src, func() ([]byte, error) {
		if checkErr = check(); checkErr != nil {
			return nil, checkErr
		}
		b.Stop = time.Now().UTC().Truncate(time.Second)
		info, err := json.MarshalIndent(b, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("describe the backup: %w", err)
		}
		return append(info, '\n'), nil
	})
	if err != nil && checkErr != nil {
		return Backup{}, err
	}
	if err != nil {
		return Backup{}, fmt.Errorf("store the backup: %w", err)
	}
	return b, nil
}

func stanzaFolder(stanza string) string { return path.Join("backup", stanza) }

func databaseFolder(stanza, database string) string {
	return path.Join(stanzaFolder(stanza), folderName(database))
}

// folderName returns the name of the folder of a database, an alias or a path.
// Letters, digits, '_', '-' and '.' stay, but for a '.' at the start; any other
// byte becomes %XX.
func folderName(database string) string {
	var name strings.Builder
	for i := range len(database) {
		c := database[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '_', c == '-', c == '.' && i > 0:
			name.WriteByte(c)
		default:
			fmt.Fprintf(&name, "%%%02X", c)
		}
	}
	return name.String()
}

// DataPath returns the path of the data of a backup, or its s3:// URL.
func (r *Repo) DataPath(stanza string, b Backup) string {
	return r.store.location(path.Join(databaseFolder(stanza, b.Database), b.ID, b.Name))
}

// Read writes the data of a backup to dst, uncompressed, and checks its
// checksum: what it wrote is good only if it returns no error.
func (r *Repo) Read(ctx context.Context, stanza string, b Backup, dst io.Writer) error {
	if err := r.store.readData(ctx, databaseFolder(stanza, b.Database), b, dst); err != nil {
		return fmt.Errorf("read the backup %s: %w", b.ID, err)
	}
	return nil
}
