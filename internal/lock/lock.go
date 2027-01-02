// Package lock lets one process at a time work on something, with a locked
// file.
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ErrLocked means that another process, or another Lock of this one, has the
// lock.
var ErrLocked = errors.New("locked by another command")

// Owner is the command that has a lock.
type Owner struct {
	Command string `json:"command"`
	Host    string `json:"host"`
	PID     int    `json:"pid"`
	// Job is the name of the record of the job, in the lock of a running one.
	Job string `json:"job,omitempty"`
}

// Lock is a lock that is held. The system releases it when the process ends,
// even after a crash.
type Lock struct {
	file *os.File
}

// Acquire locks the file at path, which it creates with its folder if missing.
// It doesn't wait: if the file is locked, it returns ErrLocked.
func Acquire(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("make the lock folder: %w", err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o640) //nolint:gosec // the path is a setting
	if err != nil {
		return nil, fmt.Errorf("open the lock file: %w", err)
	}
	if err := flock(file, syscall.LOCK_EX); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrLocked
		} else {
			err = fmt.Errorf("lock %s: %w", path, err)
		}
		return nil, errors.Join(err, file.Close())
	}
	// A process that was killed left its owner there.
	if err := file.Truncate(0); err != nil {
		return nil, errors.Join(fmt.Errorf("clear the lock file: %w", err), file.Close())
	}
	return &Lock{file: file}, nil
}

// Create makes the file at path and locks it, until Remove. If another process
// has locked or removed it meanwhile, as one that calls TakeOver, it returns
// ErrLocked: use another path. If the file system has no locks, the error is
// errors.ErrUnsupported, and there is no file.
func Create(path string) (*Lock, error) {
	//nolint:gosec // the path is a setting, and the members of the group may check the lock
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o660)
	if err != nil {
		return nil, fmt.Errorf("make the lock file: %w", err)
	}
	err = flock(file, syscall.LOCK_EX)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return nil, errors.Join(ErrLocked, file.Close())
	case errors.Is(err, syscall.ENOLCK), errors.Is(err, errors.ErrUnsupported):
		return nil, errors.Join(errors.ErrUnsupported, os.Remove(path), file.Close())
	case err != nil:
		return nil, errors.Join(fmt.Errorf("lock %s: %w", path, err), os.Remove(path), file.Close())
	}
	return checkPath(file, path)
}

// TakeOver locks a file that Create made, if the process that had its lock has
// ended without Remove. Otherwise it returns ErrLocked, or fs.ErrNotExist if
// there is no file.
func TakeOver(path string) (*Lock, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // the path is a setting
	if err != nil {
		return nil, fmt.Errorf("open the lock file: %w", err)
	}
	if err := flock(file, syscall.LOCK_EX); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrLocked
		} else {
			err = fmt.Errorf("lock %s: %w", path, err)
		}
		return nil, errors.Join(err, file.Close())
	}
	return checkPath(file, path)
}

// checkPath returns the lock of a file, or ErrLocked if the file is not at path
// any more: another process had its lock first, and removed it.
func checkPath(file *os.File, path string) (*Lock, error) {
	mine, err := file.Stat()
	if err == nil {
		var now os.FileInfo
		now, err = os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !os.SameFile(mine, now) {
			return nil, errors.Join(ErrLocked, file.Close())
		}
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("check the lock file: %w", err), file.Close())
	}
	return &Lock{file: file}, nil
}

// Remove deletes the file of a lock of Create or TakeOver, and releases it.
func (l *Lock) Remove() error {
	err := os.Remove(l.file.Name())
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err := errors.Join(err, l.file.Close()); err != nil {
		return fmt.Errorf("remove the lock: %w", err)
	}
	return nil
}

// SetOwner records who has the lock, for OwnerOf, also on other hosts that share
// the file.
func (l *Lock) SetOwner(owner Owner) error {
	data, err := json.Marshal(owner)
	if err == nil {
		_, err = l.file.WriteAt(data, 0)
	}
	if err == nil {
		// On a network share, the others don't see it before.
		err = l.file.Sync()
	}
	if err != nil {
		return fmt.Errorf("record the owner of the lock: %w", err)
	}
	return nil
}

// Release releases the lock. It keeps the file: another process may have opened
// it already, and would lock a file that later ones don't see.
func (l *Lock) Release() error {
	if err := errors.Join(l.file.Truncate(0), l.file.Close()); err != nil {
		return fmt.Errorf("release the lock: %w", err)
	}
	return nil
}

// OwnerOf returns who has the lock of the file at path. It is empty if nobody
// has the lock or its owner is not recorded. It may be of a process that was
// killed, so it means something only if the lock is held.
func OwnerOf(path string) (Owner, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the path is a setting
	if errors.Is(err, fs.ErrNotExist) {
		return Owner{}, nil
	}
	if err != nil {
		return Owner{}, fmt.Errorf("read the owner of the lock: %w", err)
	}
	var owner Owner
	if err := json.Unmarshal(data, &owner); err != nil {
		return Owner{}, nil //nolint:nilerr // it is empty, or being written
	}
	return owner, nil
}

// HasOpen tells whether a process of this host has the file at path open, as
// the owner of its lock does. It needs the folder /proc of Linux.
func HasOpen(pid int, path string) (bool, error) {
	file, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find the lock file: %w", err)
	}
	folder := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find the open files of the process %d: %w", pid, err)
	}
	for _, entry := range entries {
		// It fails if the process closed the file meanwhile.
		if open, err := os.Stat(filepath.Join(folder, entry.Name())); err == nil && os.SameFile(open, file) {
			return true, nil
		}
	}
	return false, nil
}

// Held tells whether a process has the lock of the file at path. For a moment
// it keeps others from acquiring it, so don't use it on a lock whose owners
// don't expect that.
func Held(path string) (_ bool, err error) {
	file, err := os.Open(path) //nolint:gosec // the path is a setting
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open the lock file: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	err = flock(file, syscall.LOCK_SH)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("check the lock %s: %w", path, err)
	}
	return false, nil
}

// flock locks a file without waiting.
func flock(file *os.File, how int) error {
	for {
		err := syscall.Flock(int(file.Fd()), how|syscall.LOCK_NB) //nolint:gosec // a descriptor fits an int
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
