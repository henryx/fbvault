package repo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fbvault/internal/storage"
)

// The types of a backup, as the flag --type has them.
const (
	Full = "full"
	Diff = "diff"
)

const (
	infoFile   = "backup.json"
	dataFile   = "database.nbk"
	newBackup  = ".new" // the backup being stored
	timeFormat = "20060102-150405"
)

// Backup describes a backup in the repository.
type Backup struct {
	ID       string    `json:"id"`
	Type     string    `json:"type"`
	Database string    `json:"database"`           // as the user named it
	BasedOn  string    `json:"based-on,omitempty"` // the ID of the full backup of a differential one
	GUID     string    `json:"guid"`               // that Firebird gave it
	Server   string    `json:"server"`             // version of the server
	Start    time.Time `json:"start"`
	Stop     time.Time `json:"stop"`
	storage.File
}

// NewID returns the ID of a backup that starts at a time. basedOn is the ID of
// the full backup of a differential one, or empty for a full one.
func NewID(start time.Time, basedOn string) string {
	stamp := start.UTC().Format(timeFormat)
	if basedOn == "" {
		return stamp + "F"
	}
	return basedOn + "_" + stamp + "D"
}

// StanzaExists tells whether stanza-create created a stanza.
func (r *Repo) StanzaExists(stanza string) (bool, error) {
	_, err := os.Stat(r.stanzaFolder(stanza))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find the stanza in the repository: %w", err)
	}
	return true, nil
}

// AllBackups returns the backups of all the databases of a stanza. Those of a
// database are together, by start time.
func (r *Repo) AllBackups(stanza string) ([]Backup, error) {
	entries, err := os.ReadDir(r.stanzaFolder(stanza))
	if err != nil {
		return nil, fmt.Errorf("list the databases: %w", err)
	}
	var all []Backup
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		backups, err := readBackups(filepath.Join(r.stanzaFolder(stanza), entry.Name()))
		if err != nil {
			return nil, err
		}
		all = append(all, backups...)
	}
	return all, nil
}

// Backups returns the backups of a database, by start time.
func (r *Repo) Backups(stanza, database string) ([]Backup, error) {
	return readBackups(r.databaseFolder(stanza, database))
}

// readBackups returns the backups in the folder of a database, which may be
// missing.
func readBackups(folder string) ([]Backup, error) {
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the backups: %w", err)
	}
	var backups []Backup
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(folder, entry.Name(), infoFile)
		data, err := os.ReadFile(path) //nolint:gosec // in the repository
		if errors.Is(err, fs.ErrNotExist) {
			// Another command may have deleted it since ReadDir.
			if _, statErr := os.Stat(filepath.Dir(path)); errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return nil, fmt.Errorf("read the backup %s: %w", entry.Name(), err)
		}
		var b Backup
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		if b.ID != entry.Name() {
			return nil, fmt.Errorf("read %s: it is of the backup %q", path, b.ID)
		}
		backups = append(backups, b)
	}
	slices.SortFunc(backups, func(a, b Backup) int {
		return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.ID, b.ID))
	})
	return backups, nil
}

// Add stores a backup, whose data is src, and returns it with its file and stop
// time. The backup appears in the repository only when it is complete. The
// caller must have the lock of the stanza.
func (r *Repo) Add(ctx context.Context, stanza string, b Backup, compressType string, src io.Reader) (_ Backup, err error) {
	folder := r.databaseFolder(stanza, b.Database)
	temporary := filepath.Join(folder, newBackup)
	// Only this one: an old backup that can't be deleted must not prevent new
	// ones.
	if err := os.RemoveAll(temporary); err != nil {
		return Backup{}, fmt.Errorf("delete an incomplete backup: %w", err)
	}
	if err := os.MkdirAll(temporary, 0o750); err != nil {
		return Backup{}, fmt.Errorf("store the backup: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(temporary))
		}
	}()

	if b.File, err = storage.Write(ctx, temporary, dataFile, compressType, src); err != nil {
		return Backup{}, fmt.Errorf("store the backup: %w", err)
	}
	b.Stop = time.Now().UTC().Truncate(time.Second)
	info, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return Backup{}, fmt.Errorf("describe the backup: %w", err)
	}
	if _, err := storage.Write(ctx, temporary, infoFile, storage.None, strings.NewReader(string(info)+"\n")); err != nil {
		return Backup{}, fmt.Errorf("store the backup: %w", err)
	}
	if err := storage.SyncFolder(temporary); err != nil {
		return Backup{}, err
	}
	if err := os.Rename(temporary, filepath.Join(folder, b.ID)); err != nil {
		return Backup{}, fmt.Errorf("store the backup: %w", err)
	}
	if err := storage.SyncFolder(folder); err != nil {
		return Backup{}, err
	}
	return b, nil
}

func (r *Repo) stanzaFolder(stanza string) string {
	return filepath.Join(r.path, "backup", stanza)
}

func (r *Repo) databaseFolder(stanza, database string) string {
	return filepath.Join(r.stanzaFolder(stanza), folderName(database))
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

// Chain returns the backups to restore, in order, for the one with an ID, or
// for the latest one if id is empty.
func (r *Repo) Chain(stanza, database, id string) ([]Backup, error) {
	backups, err := r.Backups(stanza, database)
	if err != nil {
		return nil, err
	}
	if len(backups) == 0 {
		return nil, fmt.Errorf("no backup of %s in the repository", database)
	}
	last := backups[len(backups)-1]
	if id != "" {
		if last, err = find(backups, id); err != nil {
			return nil, err
		}
	}
	if last.BasedOn == "" {
		return []Backup{last}, nil
	}
	full, err := find(backups, last.BasedOn)
	if err != nil {
		return nil, fmt.Errorf("the backup %s needs another one: %w", last.ID, err)
	}
	return []Backup{full, last}, nil
}

func find(backups []Backup, id string) (Backup, error) {
	i := slices.IndexFunc(backups, func(b Backup) bool { return b.ID == id })
	if i < 0 {
		return Backup{}, fmt.Errorf("the backup %s is not in the repository", id)
	}
	return backups[i], nil
}

// DataPath returns the path of the data of a backup.
func (r *Repo) DataPath(stanza string, b Backup) string {
	return filepath.Join(r.databaseFolder(stanza, b.Database), b.ID, b.Name)
}

// Read writes the data of a backup to dst, uncompressed, and checks its
// checksum: what it wrote is good only if it returns no error.
func (r *Repo) Read(ctx context.Context, stanza string, b Backup, dst io.Writer) error {
	if err := storage.Read(ctx, filepath.Join(r.databaseFolder(stanza, b.Database), b.ID), b.File, dst); err != nil {
		return fmt.Errorf("read the backup %s: %w", b.ID, err)
	}
	return nil
}
