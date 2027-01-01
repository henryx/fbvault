package repo

import (
	"context"
	"io"
	"sync"

	"fbvault/internal/lock"
)

// store is where a repository keeps its files. The paths are in the repository,
// with '/'. If something is not there, the error is fs.ErrNotExist.
type store interface {
	// location returns the name of a file for the user.
	location(path string) string
	// list returns the names of the files and of the folders in a folder.
	list(ctx context.Context, folder string) (files, folders []string, err error)
	read(ctx context.Context, path string) ([]byte, error)
	// replace writes a file, whose readers find the old content or the new one.
	replace(ctx context.Context, path string, data []byte) error
	// remove deletes a file. It is not an error if there is none.
	remove(ctx context.Context, path string) error
	createFolder(ctx context.Context, path string) error
	folderExists(ctx context.Context, path string) (bool, error)

	// descriptions returns those of the complete backups in the folder of a
	// database, which may be missing.
	descriptions(ctx context.Context, folder string) ([]description, error)
	backupExists(ctx context.Context, folder, id string) (bool, error)
	// add stores a backup and its description, which describe returns once the
	// data is stored; if it fails, add stores nothing. The backup appears only
	// when it is complete. It sets the file of b.
	add(ctx context.Context, folder string, b *Backup, compressType string, src io.Reader, describe func() ([]byte, error)) error
	// delete deletes a backup, which disappears at once.
	delete(ctx context.Context, folder, id string) error
	readData(ctx context.Context, folder string, b Backup, dst io.Writer) error

	// acquire takes a lock without waiting, or returns lock.ErrLocked.
	acquire(ctx context.Context, path string, owner lock.Owner) (Lock, error)
	// acquireRunning is acquire for the lock of the running job, by the owner of
	// the lock of the stanza: no other job can run, but one that was killed may
	// have left it.
	acquireRunning(ctx context.Context, path string, owner lock.Owner) (Lock, error)
	// forgetRunning frees that lock, if a killed job left it.
	forgetRunning(ctx context.Context, path string) error
	// holder tells whether a lock is held, and by whom: empty if unknown.
	holder(ctx context.Context, path string) (owner lock.Owner, held bool, err error)
}

// description is the content of the backup.json of a backup, or why there is
// none.
type description struct {
	id   string
	data []byte
	err  error
}

// readers is how many files are read together.
const readers = 8

// content is that of a file, or why it can't be read.
type content struct {
	data []byte
	err  error
}

// readTogether reads files, and returns their contents in the same order. In a
// bucket each takes the time of a request.
func readTogether(ctx context.Context, s store, paths []string) []content {
	contents := make([]content, len(paths))
	next := make(chan int)
	var wg sync.WaitGroup
	// They end when next is closed.
	for range min(readers, len(paths)) {
		wg.Go(func() {
			for i := range next {
				contents[i].data, contents[i].err = s.read(ctx, paths[i])
			}
		})
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()
	return contents
}

// Lock is a lock that this process holds.
type Lock interface {
	// Guard returns a context that is done when ctx is, or when this process has
	// lost the lock, or another one asked it to stop: its cause then says so. The
	// caller must call the function at the end.
	Guard(ctx context.Context) (context.Context, context.CancelFunc)
	// Release releases the lock, also if ctx is done. It fails if this process had lost it.
	Release(ctx context.Context) error
}
