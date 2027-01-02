package local

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/lock"
)

// spool is the folder that the Firebird server and FBVault share. The name of
// each file has the token of its process, which keeps a lock with that token
// while it has files there: so the others know which files are in use, whatever
// the repository of their commands.
type spool struct {
	server string // its path on the server
	local  string // its path here
	prefix string // of the files of the stanza: other stanzas may use the folder
	inUse  *inUse
}

// inUse are the files that this process is using. It is safe for concurrent use.
type inUse struct {
	mu    sync.Mutex // protects the fields below
	names map[string]bool
	token string     // of the files, while there are some
	held  *lock.Lock // nil if the file system has no locks
}

func (u *inUse) has(name string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.names[name]
}

func (u *inUse) isToken(token string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return token != "" && u.token == token
}

func newSpool(cfg *config.Config) spool {
	return spool{
		server: cfg.SpoolPath, local: cfg.SpoolLocalPath, prefix: "fbvault-" + cfg.Stanza + "-",
		inUse: &inUse{names: make(map[string]bool)},
	}
}

const (
	lockExtension = ".lock"
	// tokenEnd is between the token of a process and the rest of a name.
	tokenEnd = "_"
)

// lockPath returns the path of the lock with a token. It starts with a '.', so
// the versions of FBVault without these locks don't delete it.
func (s spool) lockPath(token string) string {
	return s.localPath("." + s.prefix + token + lockExtension)
}

// serverPath returns the path of a file on the server, which may run on
// Windows.
func (s spool) serverPath(name string) string {
	separator := "/"
	if strings.Contains(s.server, `\`) && !strings.Contains(s.server, "/") {
		separator = `\`
	}
	return strings.TrimSuffix(s.server, separator) + separator + name
}

func (s spool) localPath(name string) string {
	return filepath.Join(s.local, name)
}

// newName returns the name of a new file, with an extension. The file is in use
// from now, before it exists, until remove.
func (s spool) newName(extension string) (string, error) {
	u := s.inUse
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.token == "" {
		token, held, err := s.lock()
		if err != nil {
			return "", fmt.Errorf("write to the spool folder (spool-local-path): %w", err)
		}
		u.token, u.held = token, held
	}
	name := s.prefix + u.token + tokenEnd + rand.Text() + extension
	u.names[name] = true
	return name, nil
}

// lock takes a lock with a new token. It is nil if the file system has no locks:
// then the commands with other repositories can't know which files are in use.
func (s spool) lock() (token string, held *lock.Lock, err error) {
	// One that cleans the folder can take a lock just before its owner does.
	for range 5 {
		token = rand.Text()
		held, err = lock.Create(s.lockPath(token))
		if errors.Is(err, errors.ErrUnsupported) {
			return token, nil, nil
		}
		if !errors.Is(err, lock.ErrLocked) {
			break
		}
	}
	return token, held, err
}

// remove deletes a file, if it exists. After an error the file is not in use
// any more, so that clean deletes it.
func (s spool) remove(name string) error {
	err := s.delete(name)
	u := s.inUse
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.names, name)
	if len(u.names) > 0 || u.token == "" {
		return err
	}
	if u.held != nil {
		err = errors.Join(err, u.held.Remove())
	}
	u.token, u.held = "", nil
	return err
}

func (s spool) delete(name string) error {
	if err := os.Remove(s.localPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete from the spool folder (spool-local-path): %w", err)
	}
	return nil
}

// freeSpace returns how many bytes are free. They are not known if the file
// system doesn't tell its size, as some on a network.
func (s spool) freeSpace() (bytes int64, known bool, err error) {
	var stat syscall.Statfs_t
	for {
		if err = syscall.Statfs(s.local, &stat); !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if errors.Is(err, errors.ErrUnsupported) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("find the free space of the spool folder (spool-local-path): %w", err)
	}
	block := stat.Frsize
	if block <= 0 {
		block = stat.Bsize
	}
	if stat.Blocks == 0 || block <= 0 {
		return 0, false, nil
	}
	if stat.Bavail > uint64(math.MaxInt64/block) { //nolint:gosec // it is positive
		return math.MaxInt64, true, nil
	}
	return int64(stat.Bavail) * block, true, nil //nolint:gosec // checked above
}

// readError returns the error of reading what, a file that the server wrote. The
// server creates its files for its own user and group, so if permission is
// denied the error says how to give it.
func (s spool) readError(what string, err error) error {
	err = fmt.Errorf("read %s in the spool folder (spool-local-path): %w", what, err)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	uid := os.Getuid()
	return fmt.Errorf("%w: give the user that runs fbvault access to the files created there: setfacl -m u:%d:rwx -m d:u:%d:rwx '%s'",
		err, uid, uid, s.local)
}

// check checks that the server and FBVault can read and write each other's
// files, and that FBVault can delete them. It does what a restore does: FBVault
// writes a backup, of one page, and the server restores it. This needs no
// database and no privilege on the server.
func (s spool) check(ctx context.Context, server Server) (err error) {
	token := rand.Text()
	backup, err := s.newName(".nbk")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.remove(backup)) }()
	database, err := s.newName(".fdb")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.remove(database)) }()

	//nolint:gosec // the server, another user, may read it as a member of the group
	if err := os.WriteFile(s.localPath(backup), firebird.SmallestBackup(token), 0o660); err != nil {
		return fmt.Errorf("write to the spool folder (spool-local-path): %w", err)
	}
	if err := server.Restore(ctx, s.serverPath(database), s.serverPath(backup)); err != nil {
		return fmt.Errorf("the server can't use the spool folder: check that spool-path (%s) and spool-local-path (%s) are the same folder, and its permissions: %w",
			s.server, s.local, err)
	}
	data, err := os.ReadFile(s.localPath(database))
	if err != nil {
		return s.readError("a file of the server", err)
	}
	if !bytes.HasSuffix(data, []byte(token)) {
		return errors.New("the server wrote a wrong file to the spool folder")
	}
	return nil
}

// clean deletes the files that a command of the stanza left in the spool folder
// because it was killed, but not those that a process is using: a command with
// another repository can run at the same time, as it has another lock of the
// stanza.
func (s spool) clean(logger *slog.Logger) error {
	entries, err := os.ReadDir(s.local)
	if err != nil {
		return fmt.Errorf("read the spool folder (spool-local-path): %w", err)
	}
	files := make(map[string][]string) // by token
	for _, entry := range entries {
		if token, ok := s.tokenOfLock(entry.Name()); ok {
			if _, found := files[token]; !found {
				files[token] = nil // a lock can be left without files
			}
		} else if token, ok := s.tokenOfFile(entry.Name()); ok {
			files[token] = append(files[token], entry.Name())
		}
	}
	for _, token := range slices.Sorted(maps.Keys(files)) {
		if err := s.cleanOf(logger, token, files[token]); err != nil {
			return err
		}
	}
	return nil
}

// tokenOfFile returns the token in the name of a file of the stanza. It is empty
// in those of the versions of FBVault without locks.
func (s spool) tokenOfFile(name string) (token string, ok bool) {
	rest, ok := strings.CutPrefix(name, s.prefix)
	// The name of another stanza may start with that of this one.
	if !ok || strings.Contains(rest, "-") {
		return "", false
	}
	if token, _, found := strings.Cut(rest, tokenEnd); found {
		return token, true
	}
	return "", true
}

func (s spool) tokenOfLock(name string) (token string, ok bool) {
	rest, ok := strings.CutPrefix(name, "."+s.prefix)
	token, isLock := strings.CutSuffix(rest, lockExtension)
	return token, ok && isLock && token != "" && !strings.Contains(token, "-")
}

// cleanOf deletes the files with a token, unless its process is using them.
func (s spool) cleanOf(logger *slog.Logger, token string, names []string) (err error) {
	// Of this process, those that it could not delete are not in use.
	if token != "" && !s.inUse.isToken(token) {
		held, lockErr := lock.TakeOver(s.lockPath(token))
		switch {
		case errors.Is(lockErr, lock.ErrLocked):
			return nil
		case errors.Is(lockErr, fs.ErrNotExist):
		case lockErr != nil:
			logger.Warn("can't tell whether a command still uses its files in the spool folder: not deleting them", "files", names, "error", lockErr)
			return nil
		default:
			defer func() { err = errors.Join(err, held.Remove()) }()
		}
	}
	for _, name := range names {
		if s.inUse.has(name) {
			continue
		}
		if _, err := os.Lstat(s.localPath(name)); errors.Is(err, fs.ErrNotExist) {
			continue // its process has deleted it meanwhile
		}
		logger.Warn("deleting a file left in the spool folder", "file", name)
		if err := s.delete(name); err != nil {
			return err
		}
	}
	return nil
}
