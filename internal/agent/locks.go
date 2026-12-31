package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"fbvault/internal/firebird"
	"fbvault/internal/storage"
)

// locks are the databases that an agent locked. It is safe for concurrent use.
type locks struct {
	mu        sync.Mutex // protects databases
	databases map[lockKey]*databaseLock
}

type lockKey struct{ stanza, database string }

// databaseLock is the lock of a database.
type databaseLock struct {
	mu   sync.Mutex // held while the agent locks or unlocks the database; protects held
	held *heldLock  // nil: the agent didn't lock it, or has unlocked it
}

// heldLock is one time that the agent locked a database.
type heldLock struct {
	released chan struct{} // closed when it is unlocked
	database firebird.Database
	guid     string // of the lock; empty: unknown
}

// identifyLimit is how long the agent may take to find the GUID of a lock.
const identifyLimit = 10 * time.Second

// identify finds the GUID of a lock that the agent has just made. Without it,
// the lock works all the same, but isLost can't tell.
func (h *heldLock) identify(ctx context.Context, logger *slog.Logger, fb Firebird, name string) {
	ctx, cancel := context.WithTimeout(ctx, identifyLimit)
	defer cancel()
	d, err := fb.Database(ctx, name)
	var header firebird.BackupHeader
	if err == nil {
		header, err = readHeader(ctx, fb, d)
	}
	if err != nil {
		logger.Debug("can't read the GUID of the lock", "database", name, "error", err)
		return
	}
	if header.Locked {
		h.database, h.guid = d, header.GUID
	}
}

// isLost tells whether someone else has unlocked the database since. If it is
// locked, that lock is not of the agent.
func (h *heldLock) isLost(ctx context.Context, fb Firebird) bool {
	if h.guid == "" {
		return false
	}
	header, err := readHeader(ctx, fb, h.database)
	return err == nil && (!header.Locked || header.GUID != h.guid)
}

func readHeader(ctx context.Context, fb Firebird, d firebird.Database) (_ firebird.BackupHeader, err error) {
	file, err := fb.OpenDatabase(ctx, d)
	if err != nil {
		return firebird.BackupHeader{}, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return file.Header()
}

// of returns the lock of the database of a request.
func (l *locks) of(r *http.Request) *databaseLock {
	key := lockKey{r.Header.Get(stanzaHeader), database(r)}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.databases == nil {
		l.databases = make(map[lockKey]*databaseLock)
	}
	if l.databases[key] == nil {
		l.databases[key] = &databaseLock{}
	}
	return l.databases[key]
}

func (d *databaseLock) current() *heldLock {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held
}

// lock locks a database until another request unlocks it, or this one ends
// because the client goes away or the agent stops.
func (s *Server) lock(w http.ResponseWriter, r *http.Request) {
	fb, name, lock := s.firebird(r), database(r), s.locks.of(r)
	// A cancelled request may lock the database all the same.
	always := context.WithoutCancel(r.Context())
	held := &heldLock{released: make(chan struct{})}
	lock.mu.Lock()
	err := r.Context().Err() // the last moment
	if err == nil {
		err = fb.LockDatabase(always, name)
	}
	if err == nil {
		held.identify(r.Context(), s.logger, fb, name)
		lock.held = held
	}
	lock.mu.Unlock()
	if err != nil {
		s.failRequest(w, r, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	if err := http.NewResponseController(w).Flush(); err != nil {
		s.logger.Debug("can't answer", "error", err) // the context is done then
	}
	select {
	case <-held.released:
		return
	case <-r.Context().Done():
	}
	lock.mu.Lock()
	defer lock.mu.Unlock()
	if lock.held != held {
		return
	}
	lock.held = nil
	logger := s.logger.With("stanza", r.Header.Get(stanzaHeader), "database", name)
	if held.isLost(always, fb) {
		logger.Warn("someone else unlocked the database during its backup")
		return
	}
	logger.Warn("unlocking the database, whose backup was interrupted")
	if err := fb.UnlockDatabase(always, name); err != nil {
		logger.Error("the database may still be locked: the next backup unlocks it, or run ALTER DATABASE END BACKUP", "error", err)
	}
}

// unlock unlocks a database, whoever locked it. It is not an error if the agent
// has just unlocked it.
func (s *Server) unlock(fb Firebird, r *http.Request) (any, error) {
	name, lock := database(r), s.locks.of(r)
	lock.mu.Lock()
	defer lock.mu.Unlock()
	if lock.held == nil {
		d, err := fb.Database(r.Context(), name)
		if err != nil || !d.Locked {
			return nil, err
		}
	}
	always := context.WithoutCancel(r.Context())
	if lock.held != nil && lock.held.isLost(always, fb) {
		s.logger.Warn("someone else unlocked the database during its backup", "stanza", r.Header.Get(stanzaHeader), "database", name)
	} else if err := fb.UnlockDatabase(always, name); err != nil {
		// The end of the request that locked it tries again.
		return nil, err
	}
	if lock.held != nil {
		close(lock.held.released)
		lock.held = nil
	}
	return nil, nil
}

var errNotLocked = errors.New("the agent doesn't hold the lock of the database, so its file may have changed")

// data sends the file of a database that this agent has locked.
func (s *Server) data(w http.ResponseWriter, r *http.Request) {
	lock := s.locks.of(r)
	held := lock.current()
	if held == nil {
		s.failRequest(w, r, errNotLocked)
		return
	}
	fb := s.firebird(r)
	d, err := fb.Database(r.Context(), database(r))
	if err != nil {
		s.failRequest(w, r, err)
		return
	}
	file, err := fb.OpenDatabase(r.Context(), d)
	if err != nil {
		s.failRequest(w, r, err)
		return
	}
	defer s.close(r, file)
	s.send(w, r, file, nil, func() error {
		if lock.current() != held {
			return errNotLocked
		}
		return nil
	})
}

// ofFile returns what get returns for the file of a database. The server tells
// its path: the client can't choose which file the agent reads.
func ofFile[T any](fb Firebird, r *http.Request, get func(firebird.File) (T, error)) (_ T, err error) {
	var none T
	d, err := fb.Database(r.Context(), database(r))
	if err != nil {
		return none, err
	}
	file, err := fb.OpenDatabase(r.Context(), d)
	if err != nil {
		return none, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return get(file)
}

// remoteDatabase is the file of a database on the machine of an agent, a
// firebird.File. Its data is storage.Compressed.
type remoteDatabase struct {
	name   string
	header func() (firebird.BackupHeader, error)
	open   func() (*transfer, error)
	data   *transfer // nil before the first Read
}

func (d *remoteDatabase) Name() string { return d.name }

func (d *remoteDatabase) Header() (firebird.BackupHeader, error) { return d.header() }

// Read reads the file as it is then: read it only while the database is locked.
func (d *remoteDatabase) Read(p []byte) (int, error) {
	if d.data == nil {
		data, err := d.open()
		if err != nil {
			return 0, err
		}
		d.data = data
	}
	return d.data.Read(p)
}

// Digest implements storage.Compressed.
func (d *remoteDatabase) Digest() (storage.Digest, error) {
	if d.data == nil {
		return storage.Digest{}, errIncomplete
	}
	return d.data.Digest()
}

func (d *remoteDatabase) Close() error {
	if d.data == nil {
		return nil
	}
	return d.data.Close()
}
