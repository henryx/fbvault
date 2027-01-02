// Package local is the Firebird side of a stanza on this host: the server, the
// spool folder that FBVault shares with it, and the files of its databases.
package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

// The extensions of the files in the spool folder. The server restores an
// archive backup with nbackup, as a physical one.
const (
	nbackupExtension = ".nbk"
	gbakExtension    = ".fbk"
)

// Server is what Firebird needs of a Firebird server. The paths are those of
// the server.
type Server interface {
	Version(ctx context.Context) (string, error)
	// Backup makes a backup of a level of a database in a new file.
	Backup(ctx context.Context, database, file string, level int) error
	Restore(ctx context.Context, database string, backups ...string) error
	// Export makes a logical backup of a database in a new file, and Import
	// restores it.
	Export(ctx context.Context, database, file string) error
	Import(ctx context.Context, database, file string) error
	// Database describes a database. While it is locked its file doesn't change.
	Database(ctx context.Context, database string) (firebird.Database, error)
	LockDatabase(ctx context.Context, database string) error
	UnlockDatabase(ctx context.Context, database string) error
	History(ctx context.Context, database string) ([]firebird.HistoryEntry, error)
}

// Firebird is the Firebird side of a stanza.
type Firebird struct {
	logger *slog.Logger
	cfg    *config.Config
	server Server
	spool  spool
}

// New returns the Firebird side of the stanza of cfg. It doesn't connect.
func New(logger *slog.Logger, cfg *config.Config, server Server) *Firebird {
	return &Firebird{logger: logger, cfg: cfg, server: server, spool: newSpool(cfg)}
}

// Version returns the version of the server.
func (f *Firebird) Version(ctx context.Context) (string, error) {
	return f.server.Version(ctx)
}

// Check checks that the server and FBVault can use each other's files in the
// spool folder.
func (f *Firebird) Check(ctx context.Context) error {
	return f.spool.check(ctx, f.server)
}

// Clean deletes the files that a command of the stanza left in the spool folder
// because it was killed, but not those that a process is using, this one or
// another.
func (f *Firebird) Clean(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clean the spool folder: %w", err)
	}
	return f.spool.clean(f.logger)
}

// Backup makes a backup of a level of a database with nbackup, and opens it.
// Closing the file deletes it.
func (f *Firebird) Backup(ctx context.Context, database string, level int) (firebird.File, error) {
	return f.make(nbackupExtension, func(path string) error {
		return f.server.Backup(ctx, database, path, level)
	})
}

// Export makes a logical backup of a database with gbak, and opens it. Closing
// the file deletes it.
func (f *Firebird) Export(ctx context.Context, database string) (firebird.File, error) {
	return f.make(gbakExtension, func(path string) error {
		return f.server.Export(ctx, database, path)
	})
}

// make opens a new file of the spool folder, which do has the server write.
func (f *Firebird) make(extension string, do func(serverPath string) error) (firebird.File, error) {
	name, err := f.spool.newName(extension)
	if err != nil {
		return nil, err
	}
	if err := do(f.spool.serverPath(name)); err != nil {
		return nil, errors.Join(err, f.spool.remove(name))
	}
	opened, err := os.Open(f.spool.localPath(name)) //nolint:gosec // in the spool folder
	if err != nil {
		return nil, errors.Join(f.spool.readError("the backup", err), f.spool.remove(name))
	}
	return &file{File: opened, remove: func() error { return f.spool.remove(name) }}, nil
}

// FreeSpace returns how many bytes are free in the spool folder for the user of
// this process. It is not known on a file system that doesn't tell.
func (f *Firebird) FreeSpace(ctx context.Context) (bytes int64, known bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, fmt.Errorf("find the free space of the spool folder: %w", err)
	}
	return f.spool.freeSpace()
}

// Receive stores a backup in the spool folder, for Restore or, if it is
// logical, for Import. write writes its data, and tells with an error if it is
// not good. It returns the name of the backup there; Discard deletes it.
func (f *Firebird) Receive(ctx context.Context, logical bool, write func(io.Writer) error) (_ string, err error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("write to the spool folder: %w", err)
	}
	extension := nbackupExtension
	if logical {
		extension = gbakExtension
	}
	name, err := f.spool.newName(extension)
	if err != nil {
		return "", err
	}
	//nolint:gosec // the server, another user, may read it as a member of the group
	received, err := os.OpenFile(f.spool.localPath(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o660)
	if err != nil {
		return "", errors.Join(fmt.Errorf("write to the spool folder (spool-local-path): %w", err), f.spool.remove(name))
	}
	// The error of Close may be that of a write, on a network share.
	if err := errors.Join(write(received), received.Close()); err != nil {
		return "", errors.Join(err, f.spool.remove(name))
	}
	return name, nil
}

// Header reads the header of a backup that Receive stored, unless it is
// logical.
func (f *Firebird) Header(ctx context.Context, name string) (_ firebird.BackupHeader, err error) {
	if err := ctx.Err(); err != nil {
		return firebird.BackupHeader{}, fmt.Errorf("read the backup in the spool folder: %w", err)
	}
	received, err := os.Open(f.spool.localPath(name)) //nolint:gosec // in the spool folder
	if err != nil {
		return firebird.BackupHeader{}, fmt.Errorf("read the backup in the spool folder (spool-local-path): %w", err)
	}
	defer func() { err = errors.Join(err, received.Close()) }()
	return firebird.ReadBackupHeader(received)
}

// Restore restores a database from a chain of backups that Receive stored, the
// full one first.
func (f *Firebird) Restore(ctx context.Context, database string, names ...string) error {
	paths := make([]string, 0, len(names))
	for _, name := range names {
		paths = append(paths, f.spool.serverPath(name))
	}
	return f.server.Restore(ctx, database, paths...)
}

// Import restores a database from a logical backup that Receive stored.
func (f *Firebird) Import(ctx context.Context, database, name string) error {
	return f.server.Import(ctx, database, f.spool.serverPath(name))
}

// Discard deletes a backup that Receive stored, also if ctx is done.
func (f *Firebird) Discard(_ context.Context, name string) error {
	return f.spool.remove(name)
}

// Database describes a database.
func (f *Firebird) Database(ctx context.Context, database string) (firebird.Database, error) {
	return f.server.Database(ctx, database)
}

// OpenDatabase opens the file of a database that Database described.
func (f *Firebird) OpenDatabase(ctx context.Context, database firebird.Database) (firebird.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read the file of the database: %w", err)
	}
	opened, err := openData(f.cfg, database.Path)
	if err != nil {
		return nil, err
	}
	return &file{File: opened}, nil
}

// LockDatabase locks the file of a database, so that it can be copied. It fails
// if the server stops answering.
func (f *Firebird) LockDatabase(ctx context.Context, database string) error {
	return defaultPatience().insist(ctx, f.logger, f.server, "the lock of the database", func(ctx context.Context) error {
		return f.server.LockDatabase(ctx, database)
	})
}

// UnlockDatabase unlocks a database. It fails if the server stops answering.
func (f *Firebird) UnlockDatabase(ctx context.Context, database string) error {
	return defaultPatience().insist(ctx, f.logger, f.server, "the unlock of the database", func(ctx context.Context) error {
		return f.server.UnlockDatabase(ctx, database)
	})
}

// History returns the runs of nbackup that Firebird recorded in a database.
func (f *Firebird) History(ctx context.Context, database string) ([]firebird.HistoryEntry, error) {
	return f.server.History(ctx, database)
}

// file is a firebird.File.
type file struct {
	*os.File
	remove func() error // nil: Close keeps the file
}

func (f *file) Header() (firebird.BackupHeader, error) {
	return firebird.ReadBackupHeader(f.File)
}

func (f *file) Close() error {
	err := f.File.Close()
	if f.remove != nil {
		err = errors.Join(err, f.remove())
	}
	return err
}
