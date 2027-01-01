package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"fbvault/internal/lock"
	"fbvault/internal/sftp"
)

// serverStore is a store in a folder of an SFTP server. As in a local folder, a
// backup appears when its folder gets its name.
type serverStore struct {
	files *sftp.Client
	// locks has its own connection, so that the lock is renewed also while the
	// other is busy or lost.
	locks *sftp.Client
	root  string
	name  string // sftp://user@host:port
}

func (s serverStore) path(name string) string { return path.Join(s.root, name) }

func (s serverStore) location(name string) string { return s.name + s.path(name) }

func (s serverStore) list(ctx context.Context, folder string) (files, folders []string, err error) {
	return s.files.ReadDir(ctx, s.path(folder))
}

func (s serverStore) read(ctx context.Context, name string) ([]byte, error) {
	return s.files.Read(ctx, s.path(name))
}

func (s serverStore) replace(ctx context.Context, name string, data []byte) error {
	return s.files.Replace(ctx, s.path(name), data)
}

func (s serverStore) remove(ctx context.Context, name string) error {
	return s.files.RemoveAll(ctx, s.path(name))
}

func (s serverStore) createFolder(ctx context.Context, name string) error {
	return s.files.MakeFolder(ctx, s.path(name))
}

func (s serverStore) folderExists(ctx context.Context, name string) (bool, error) {
	return s.files.Exists(ctx, s.path(name))
}

func (s serverStore) backupExists(ctx context.Context, folder, id string) (bool, error) {
	return s.folderExists(ctx, path.Join(folder, id))
}

func (s serverStore) descriptions(ctx context.Context, folder string) ([]description, error) {
	_, folders, err := s.list(ctx, folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids, files []string
	for _, id := range folders {
		if !strings.HasPrefix(id, ".") {
			ids, files = append(ids, id), append(files, path.Join(folder, id, infoFile))
		}
	}
	var found []description
	for i, c := range readTogether(ctx, s, files) {
		if errors.Is(c.err, fs.ErrNotExist) {
			// Another command may have deleted the backup since.
			exists, err := s.backupExists(ctx, folder, ids[i])
			if err != nil {
				return nil, fmt.Errorf("read the backup %s: %w", ids[i], err)
			}
			if exists {
				found = append(found, description{id: ids[i], err: errors.New("the file is missing")})
			}
			continue
		}
		if c.err != nil {
			return nil, fmt.Errorf("read the backup %s: %w", ids[i], c.err)
		}
		found = append(found, description{id: ids[i], data: c.data})
	}
	return found, nil
}

func (s serverStore) add(ctx context.Context, folder string, b *Backup, compressType string, src io.Reader, describe func() ([]byte, error)) (err error) {
	if err := s.clean(ctx, folder); err != nil {
		return err
	}
	// It has the ID: a command that lost its lock must not touch that of another.
	temporary := path.Join(folder, newBackup+"-"+b.ID)
	if err := s.createFolder(ctx, temporary); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
			defer cancel()
			err = errors.Join(err, s.remove(cleanCtx, temporary))
		}
	}()
	b.File, err = encodeTo(ctx, b.dataFile(), compressType, src, func(name string, data io.Reader) error {
		return s.files.Upload(ctx, s.path(path.Join(temporary, name)), data)
	})
	if err != nil {
		return err
	}
	info, err := describe()
	if err != nil {
		return err
	}
	if err := s.replace(ctx, path.Join(temporary, infoFile), info); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err // the lock may be lost
	}
	return s.files.Rename(ctx, s.path(temporary), s.path(path.Join(folder, b.ID)))
}

// clean deletes from the folder of a database what a command that was killed
// left. The caller has the lock of the stanza.
func (s serverStore) clean(ctx context.Context, folder string) error {
	_, folders, err := s.list(ctx, folder)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("find the incomplete backups: %w", err)
	}
	for _, name := range folders {
		if strings.HasPrefix(name, newBackup) || strings.HasPrefix(name, deletedBackup) {
			if err := s.remove(ctx, path.Join(folder, name)); err != nil {
				return fmt.Errorf("delete an incomplete backup: %w", err)
			}
		}
	}
	return nil
}

func (s serverStore) delete(ctx context.Context, folder, id string) error {
	if err := s.clean(ctx, folder); err != nil {
		return err
	}
	deleted := path.Join(folder, deletedBackup+"-"+id)
	if err := s.files.Rename(ctx, s.path(path.Join(folder, id)), s.path(deleted)); err != nil {
		return err
	}
	if err := s.remove(ctx, deleted); err != nil {
		return err
	}
	// The folder of a database goes with its last backup.
	files, folders, err := s.list(ctx, folder)
	if err == nil && len(files)+len(folders) == 0 {
		err = s.files.RemoveFolder(ctx, s.path(folder))
	}
	if err != nil {
		return fmt.Errorf("delete the folder of the database: %w", err)
	}
	return nil
}

func (s serverStore) readData(ctx context.Context, folder string, b Backup, dst io.Writer) error {
	file := path.Join(folder, b.ID, b.Name)
	body, err := s.files.Open(ctx, s.path(file))
	return decodeFrom(ctx, body, err, b.File, s.location(file), dst)
}

func (s serverStore) register(name string) register { return folderRegister{s.locks, s.path(name)} }

func (s serverStore) acquire(ctx context.Context, name string, owner lock.Owner) (Lock, error) {
	return takeLease(ctx, s.register(name), owner, "")
}

func (s serverStore) acquireRunning(ctx context.Context, name string, owner lock.Owner) (Lock, error) {
	return takeLease(ctx, s.register(name), owner, anyToken)
}

func (s serverStore) forgetRunning(ctx context.Context, name string) (err error) {
	r := s.register(name)
	for range 5 {
		_, version, _, readErr := r.read(ctx)
		if errors.Is(readErr, fs.ErrNotExist) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if err = r.clear(ctx, version); !errors.Is(err, errChanged) {
			break
		}
	}
	return err
}

func (s serverStore) holder(ctx context.Context, name string) (lock.Owner, bool, error) {
	return leaseHolder(ctx, s.register(name))
}

var _ lockFiles = (*sftp.Client)(nil)
