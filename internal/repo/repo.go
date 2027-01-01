// Package repo keeps the backups in the repository, a folder, here or on an SFTP
// server, or a part of an S3 bucket, with this layout:
//
//	backup/<stanza>/<database>/<ID>/  a backup: backup.json describes it, and
//	                                  database.nbk (.zst, .gz) is its data
//	job/<stanza>/                     the last jobs, a JSON file for each
//	lock/<stanza>.lock                the lock of a stanza, unless it is elsewhere
package repo

import (
	"context"
	"fmt"
	"path"
	"path/filepath"

	"fbvault/internal/lock"
	"fbvault/internal/s3"
	"fbvault/internal/sftp"
)

const lockFolder = "lock"

// Repo is a repository.
type Repo struct {
	store store
}

// New returns the repository in the folder path, which may not exist yet.
func New(path string) *Repo {
	return &Repo{store: localStore{path}}
}

// NewS3 returns the repository in the bucket of a client, in the objects whose
// keys start with prefix.
func NewS3(client *s3.Client, prefix string) *Repo {
	return &Repo{store: newBucketStore(client, prefix)}
}

// NewSFTP returns the repository in the folder path of the SFTP server at name,
// as sftp://user@host:port. files and locks are two clients of it, because the
// locks need a connection of their own.
func NewSFTP(files, locks *sftp.Client, name, path string) *Repo {
	return &Repo{store: serverStore{files: files, locks: locks, root: path, name: name}}
}

// leaseStore is a store on a server, whose locks are leases.
type leaseStore interface{ register(path string) register }

// LockFolder returns the folder of the stanza locks in the repository, which
// must be local.
func (r *Repo) LockFolder() string {
	return filepath.FromSlash(r.store.location(lockFolder))
}

// CreateLockFolder creates the folder of the stanza locks, if it is missing, and
// so that of the repository.
func (r *Repo) CreateLockFolder(ctx context.Context) error {
	if err := r.store.createFolder(ctx, lockFolder); err != nil {
		return fmt.Errorf("create the repository: %w", err)
	}
	return nil
}

// CreateStanza creates the folders of a stanza. It keeps what they have if they
// exist.
func (r *Repo) CreateStanza(ctx context.Context, stanza string) error {
	if err := r.store.createFolder(ctx, stanzaFolder(stanza)); err != nil {
		return fmt.Errorf("create the stanza in the repository: %w", err)
	}
	return nil
}

func lockFile(stanza string) string { return path.Join(lockFolder, stanza+".lock") }

// AcquireLock takes the lock of a stanza on the server of the repository. If
// another command has it, the error is lock.ErrLocked, and LockOwner tells which.
func (r *Repo) AcquireLock(ctx context.Context, stanza string, owner lock.Owner) (Lock, error) {
	return r.store.acquire(ctx, lockFile(stanza), owner)
}

// LockOwner returns which command has the lock that AcquireLock takes, or an
// empty one if it is free or unknown.
func (r *Repo) LockOwner(ctx context.Context, stanza string) (lock.Owner, error) {
	owner, held, err := r.store.holder(ctx, lockFile(stanza))
	if !held {
		owner = lock.Owner{}
	}
	return owner, err
}

// AskToStop asks the command that has the lock of a stanza on the server to
// stop, and returns the token of its lock for EvictLock, empty if there is none.
func (r *Repo) AskToStop(ctx context.Context, stanza string) (token string, err error) {
	return askLeaseToStop(ctx, r.store.(leaseStore).register(lockFile(stanza)))
}

// EvictLock is AcquireLock, but it also takes the lock from the command that has
// it with a token.
func (r *Repo) EvictLock(ctx context.Context, stanza string, owner lock.Owner, token string) (Lock, error) {
	return takeLease(ctx, r.store.(leaseStore).register(lockFile(stanza)), owner, token)
}
