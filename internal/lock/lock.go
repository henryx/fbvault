// Package lock lets one process at a time work on something, with a locked
// file.
package lock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// ErrLocked means that another process, or another Lock of this one, has the
// lock.
var ErrLocked = errors.New("locked by another command")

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
	return &Lock{file: file}, nil
}

// Release releases the lock. It keeps the file: another process may have opened
// it already, and would lock a file that later ones don't see.
func (l *Lock) Release() error {
	if err := l.file.Close(); err != nil {
		return fmt.Errorf("release the lock: %w", err)
	}
	return nil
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
