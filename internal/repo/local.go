package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"fbvault/internal/lock"
	"fbvault/internal/storage"
)

const (
	newBackup     = ".new"     // the backup being stored
	deletedBackup = ".deleted" // the backup being deleted
)

// localStore is a store in a folder.
type localStore struct{ root string }

func (s localStore) location(path string) string {
	return filepath.Join(s.root, filepath.FromSlash(path))
}

func (s localStore) list(_ context.Context, folder string) (files, folders []string, err error) {
	entries, err := os.ReadDir(s.location(folder))
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			folders = append(folders, entry.Name())
		} else {
			files = append(files, entry.Name())
		}
	}
	return files, folders, nil
}

func (s localStore) read(_ context.Context, path string) ([]byte, error) {
	return os.ReadFile(s.location(path))
}

// replace writes a file so that a reader finds the old content or the new one,
// never a part, also after a crash of the system.
func (s localStore) replace(_ context.Context, path string, data []byte) error {
	target := s.location(path)
	temporary := filepath.Join(filepath.Dir(target), "."+filepath.Base(target))
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640) //nolint:gosec // in the repository
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, target); err != nil {
		return err
	}
	return storage.SyncFolder(filepath.Dir(target))
}

func (s localStore) remove(_ context.Context, path string) error {
	if err := os.Remove(s.location(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s localStore) createFolder(_ context.Context, path string) error {
	return makeFolder(s.location(path))
}

// makeFolder creates a folder, and those above it, if they are missing. The new
// ones survive a crash of the system: it syncs the folder that each is in.
func makeFolder(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return os.MkdirAll(path, 0o750) // creates nothing, but fails if path is a file
	}
	parent := filepath.Dir(path)
	if err := makeFolder(parent); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return storage.SyncFolder(parent)
}

func (s localStore) folderExists(_ context.Context, path string) (bool, error) {
	_, err := os.Stat(s.location(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s localStore) backupExists(ctx context.Context, folder, id string) (bool, error) {
	return s.folderExists(ctx, folder+"/"+id)
}

func (s localStore) descriptions(_ context.Context, folder string) ([]description, error) {
	path := s.location(folder)
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []description
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		file := filepath.Join(path, entry.Name(), infoFile)
		data, err := os.ReadFile(file) //nolint:gosec // in the repository
		if errors.Is(err, syscall.ENOTDIR) {
			continue // a file, not of FBVault; entry.IsDir would leave out a link to a folder too
		}
		if errors.Is(err, fs.ErrNotExist) {
			// Another command may have deleted it since ReadDir.
			if _, statErr := os.Stat(filepath.Dir(file)); errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			found = append(found, description{id: entry.Name(), err: errors.New("the file is missing")})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read the backup %s: %w", entry.Name(), err)
		}
		found = append(found, description{id: entry.Name(), data: data})
	}
	return found, nil
}

func (s localStore) add(ctx context.Context, folder string, b *Backup, compressType string, src io.Reader, describe func() ([]byte, error)) (err error) {
	path := s.location(folder)
	temporary := filepath.Join(path, newBackup)
	// Only this one: an old backup that can't be deleted must not prevent new
	// ones.
	if err := os.RemoveAll(temporary); err != nil {
		return fmt.Errorf("delete an incomplete backup: %w", err)
	}
	if err := makeFolder(path); err != nil {
		return err
	}
	if err := os.Mkdir(temporary, 0o750); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(temporary))
		}
	}()

	if b.File, err = storage.Write(ctx, temporary, b.dataFile(), compressType, src); err != nil {
		return err
	}
	info, err := describe()
	if err != nil {
		return err
	}
	if _, err := storage.Write(ctx, temporary, infoFile, storage.None, strings.NewReader(string(info))); err != nil {
		return err
	}
	if err := storage.SyncFolder(temporary); err != nil {
		return err
	}
	if err := os.Rename(temporary, filepath.Join(path, b.ID)); err != nil {
		return err
	}
	if err := storage.SyncFolder(path); err != nil {
		return fmt.Errorf("the backup %s is stored, but may not survive a crash of the system: %w", b.ID, err)
	}
	return nil
}

func (s localStore) delete(_ context.Context, folder, id string) error {
	path := s.location(folder)
	if err := cleanFolder(path); err != nil {
		return err
	}
	deleted := filepath.Join(path, deletedBackup)
	if err := os.Rename(filepath.Join(path, id), deleted); err != nil {
		return err
	}
	if err := storage.SyncFolder(path); err != nil {
		return err
	}
	if err := os.RemoveAll(deleted); err != nil {
		return err
	}
	// The folder of a database goes with its last backup.
	err := os.Remove(path)
	if err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("delete the folder of the database: %w", err)
	}
	return nil
}

// cleanFolder deletes from the folder of a database what a command that was
// killed left: a backup half stored or half deleted.
func cleanFolder(folder string) error {
	for _, name := range []string{newBackup, deletedBackup} {
		if err := os.RemoveAll(filepath.Join(folder, name)); err != nil {
			return fmt.Errorf("delete an incomplete backup: %w", err)
		}
	}
	return nil
}

func (s localStore) readData(ctx context.Context, folder string, b Backup, dst io.Writer) error {
	return storage.Read(ctx, filepath.Join(s.location(folder), b.ID), b.File, dst)
}

// FileLock is a lock of a local file, which can't be lost.
type FileLock struct{ Lock *lock.Lock }

// Release implements Lock.
func (l FileLock) Release(context.Context) error { return l.Lock.Release() }

// Guard implements Lock.
func (FileLock) Guard(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}

func (s localStore) acquire(_ context.Context, path string, owner lock.Owner) (Lock, error) {
	held, err := lock.Acquire(s.location(path))
	if err != nil {
		return nil, err
	}
	if err := held.SetOwner(owner); err != nil {
		return nil, errors.Join(err, held.Release())
	}
	return FileLock{held}, nil
}

// acquireRunning implements store. The system has released the lock of a killed
// job, but who reads the jobs may have it for a moment.
func (s localStore) acquireRunning(ctx context.Context, path string, owner lock.Owner) (Lock, error) {
	deadline := time.After(5 * time.Second)
	for {
		held, err := s.acquire(ctx, path, owner)
		if !errors.Is(err, lock.ErrLocked) {
			return held, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-deadline:
			return nil, err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (localStore) forgetRunning(context.Context, string) error { return nil }

func (s localStore) holder(_ context.Context, path string) (lock.Owner, bool, error) {
	held, err := lock.Held(s.location(path))
	if err != nil {
		return lock.Owner{}, false, err
	}
	owner, err := lock.OwnerOf(s.location(path))
	return owner, held, err
}
