package repo

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"time"
)

// A lock on an SFTP server is a folder of numbered files, its versions, and the
// highest is the current one. SFTP can't replace a file only if it has not
// changed, but it can make a hard link only if its name is not taken: of the
// commands that read a version, only one can make the next.
//
// That needs each version to stay for as long as a command that read the one
// before may still try to make it. So the highest is never deleted, a free lock
// is a version too, and the others are deleted only after versionKept, far more
// than the versionLimit in which a command must have made its own.
const (
	versionLimit = leaseSafe
	versionKept  = 10 * time.Minute
	// versionTemp starts the names of the files to link.
	versionTemp = "new."
)

// versionFree is the content of a free lock. An empty file is not one: the
// server may have lost the content in a crash.
var versionFree = []byte("free")

// lockFiles is what a folderRegister needs of an SFTP client. If something is
// not there, the error is fs.ErrNotExist.
type lockFiles interface {
	// ModTimes returns when the files in a folder were written, by the clock of
	// the server.
	ModTimes(ctx context.Context, folder string) (map[string]time.Time, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// WriteNew writes a file that must not exist, and returns its time.
	WriteNew(ctx context.Context, path string, data []byte) (time.Time, error)
	// Link makes a hard link, and fails if there is something at path.
	Link(ctx context.Context, existing, path string) error
	Remove(ctx context.Context, path string) error
	MkdirAll(ctx context.Context, folder string) error
}

// folderRegister is a register in the numbered files of a folder.
type folderRegister struct {
	files  lockFiles
	folder string
}

// versions returns the files in the folder, and the highest version: 0 if there
// is none.
func (r folderRegister) versions(ctx context.Context) (files map[string]time.Time, highest uint64, err error) {
	files, err = r.files.ModTimes(ctx, r.folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("list the files of the lock: %w", err)
	}
	for name := range files {
		if n, err := strconv.ParseUint(name, 10, 64); err == nil {
			highest = max(highest, n)
		}
	}
	return files, highest, nil
}

func (r folderRegister) path(version uint64) string {
	return path.Join(r.folder, strconv.FormatUint(version, 10))
}

// current returns the highest version, with its content and its time. If there
// is none it returns that of a free lock.
func (r folderRegister) current(ctx context.Context) (version uint64, data []byte, written time.Time, err error) {
	// Others can make versions and delete the old ones meanwhile.
	for range 5 {
		var files map[string]time.Time
		if files, version, err = r.versions(ctx); err != nil {
			return 0, nil, time.Time{}, err
		}
		if version == 0 {
			return 0, versionFree, time.Time{}, nil
		}
		data, err = r.files.ReadFile(ctx, r.path(version))
		if err == nil {
			return version, data, files[strconv.FormatUint(version, 10)], nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return 0, nil, time.Time{}, fmt.Errorf("read the lock: %w", err)
}

func (r folderRegister) read(ctx context.Context) (data []byte, version string, age time.Duration, err error) {
	n, data, written, err := r.current(ctx)
	if err != nil {
		return nil, "", 0, err
	}
	if bytes.Equal(data, versionFree) {
		return nil, "", 0, fmt.Errorf("the lock is free: %w", fs.ErrNotExist)
	}
	// SFTP doesn't tell the time of the server, but a new file has it.
	temp, now, err := r.newTemp(ctx, nil)
	if err != nil {
		return nil, "", 0, err
	}
	if err := r.files.Remove(ctx, temp); err != nil {
		return nil, "", 0, fmt.Errorf("delete a file of the lock: %w", err)
	}
	return data, strconv.FormatUint(n, 10), now.Sub(written), nil
}

// newTemp writes a file to link, and returns its path and its time.
func (r folderRegister) newTemp(ctx context.Context, data []byte) (string, time.Time, error) {
	temp := path.Join(r.folder, versionTemp+rand.Text())
	now, err := r.files.WriteNew(ctx, temp, data)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("write a file of the lock: %w", err)
	}
	return temp, now, nil
}

func (r folderRegister) write(ctx context.Context, data []byte, version string) (string, error) {
	started := time.Now()
	if err := r.files.MkdirAll(ctx, r.folder); err != nil {
		return "", fmt.Errorf("make the folder of the lock: %w", err)
	}
	n, content, _, err := r.current(ctx)
	if err != nil {
		return "", err
	}
	if free := bytes.Equal(content, versionFree); free != (version == "") || !free && strconv.FormatUint(n, 10) != version {
		return "", errChanged
	}
	// It is as old as the time before the link, so others never see the lock
	// younger than its owner does.
	temp, now, err := r.newTemp(ctx, data)
	if err != nil {
		return "", err
	}
	// If it fails or the command is killed, clean deletes it later.
	defer func() { _ = r.files.Remove(ctx, temp) }()
	if time.Since(started) > versionLimit {
		return "", errors.New("write the lock: the server is too slow")
	}
	linkErr := r.files.Link(ctx, temp, r.path(n+1))
	files, highest, err := r.versions(ctx)
	switch {
	case err != nil:
		return "", errors.Join(linkErr, err)
	case linkErr != nil && highest == n:
		return "", fmt.Errorf("write the lock, which needs a file system with hard links: %w", linkErr)
	case linkErr != nil, highest != n+1, time.Since(started) > versionLimit:
		// The server doesn't say why a link fails: its name is taken, maybe by
		// this same command, if an answer was lost.
		return "", errChanged
	}
	r.clean(ctx, files, highest, now)
	return strconv.FormatUint(n+1, 10), nil
}

// clean deletes the old files. It ignores the errors, as the next one tries
// again.
func (r folderRegister) clean(ctx context.Context, files map[string]time.Time, highest uint64, now time.Time) {
	for name, written := range files {
		n, err := strconv.ParseUint(name, 10, 64)
		if old := err == nil && n < highest || strings.HasPrefix(name, versionTemp); old && now.Sub(written) > versionKept {
			_ = r.files.Remove(ctx, path.Join(r.folder, name))
		}
	}
}

func (r folderRegister) clear(ctx context.Context, version string) error {
	_, err := r.write(ctx, versionFree, version)
	if !errors.Is(err, errChanged) {
		return err
	}
	if _, _, _, readErr := r.read(ctx); errors.Is(readErr, fs.ErrNotExist) {
		return nil
	}
	return err
}
