package agent

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/storage"
)

type fakeFile struct {
	io.Reader
	header firebird.BackupHeader
	closed func()
}

func (f *fakeFile) Name() string                           { return "/spool/a.nbk" }
func (f *fakeFile) Header() (firebird.BackupHeader, error) { return f.header, nil }
func (f *fakeFile) Close() error                           { f.closed(); return nil }

// brokenReader fails after some data.
type brokenReader struct{ data io.Reader }

func (b brokenReader) Read(p []byte) (int, error) {
	n, err := b.data.Read(p)
	if errors.Is(err, io.EOF) {
		err = errors.New("disk è broken")
	}
	return n, err
}

// lockable is a Firebird side with a database. It is safe for concurrent use.
type lockable struct {
	Firebird
	mu     sync.Mutex // protects the fields below
	locked bool
	locks  int    // how many times it was locked
	closed int    // files
	guid   string // of the lock, if it is not {A}
	err    error
	data   func() io.Reader
}

func (l *lockable) file() *fakeFile {
	l.mu.Lock()
	defer l.mu.Unlock()
	header := firebird.BackupHeader{Level: 1, GUID: cmp.Or(l.guid, "{A}"), BasedOn: "{B}", Locked: l.locked}
	return &fakeFile{Reader: l.data(), header: header, closed: func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.closed++
	}}
}

func (l *lockable) Backup(_ context.Context, database string, level int) (firebird.File, error) {
	if l.err != nil {
		return nil, l.err
	}
	if database != "Sales è" || level != 1 {
		return nil, errors.New("wrong parameters")
	}
	return l.file(), nil
}

func (l *lockable) Database(_ context.Context, database string) (firebird.Database, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return firebird.Database{Name: database, Path: "/data/sales.fdb", Locked: l.locked}, nil
}

func (l *lockable) OpenDatabase(_ context.Context, d firebird.Database) (firebird.File, error) {
	if d.Path != "/data/sales.fdb" {
		return nil, errors.New("not the path of the server")
	}
	return l.file(), nil
}

func (l *lockable) set(locked bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locked == locked {
		return errors.New("already so")
	}
	l.locked = locked
	if locked {
		l.locks++
	}
	return nil
}

func (l *lockable) LockDatabase(context.Context, string) error   { return l.set(true) }
func (l *lockable) UnlockDatabase(context.Context, string) error { return l.set(false) }

func (l *lockable) isLocked() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.locked
}

// connected returns a client connected to an agent with HTTP/2.
func connected(t *testing.T, fb Firebird) (*Client, *httptest.Server) {
	t.Helper()
	server := NewServer(slog.New(slog.DiscardHandler), &config.AgentConfig{Stanzas: map[string]*config.Config{
		"sales": {StanzaKey: key, AllowRestore: true}, "locked": {StanzaKey: key},
	}},
		func(*config.Config) Firebird { return fb })
	listening := httptest.NewUnstartedServer(server.handler())
	listening.EnableHTTP2 = true
	listening.StartTLS()
	t.Cleanup(listening.Close)
	return &Client{
		http: listening.Client(), address: listening.Listener.Addr().String(), stanza: "sales", key: key,
		compressType: storage.Zstd, held: make(map[any]func()),
	}, listening
}

func TestTransfer(t *testing.T) {
	data := strings.Repeat("firebird ", 100000)
	fb := &lockable{data: func() io.Reader { return strings.NewReader(data) }}
	client, _ := connected(t, fb)

	file, err := client.Backup(t.Context(), "Sales è", 1)
	require.NoError(t, err)
	header, err := file.Header()
	require.NoError(t, err)
	assert.Equal(t, firebird.BackupHeader{Level: 1, GUID: "{A}", BasedOn: "{B}"}, header)
	folder := t.TempDir()
	stored, err := storage.Write(t.Context(), folder, "a", storage.Zstd, file)
	require.NoError(t, err)
	assert.Equal(t, int64(len(data)), stored.Size)
	assert.Less(t, stored.StoredSize, stored.Size)
	require.NoError(t, file.Close())
	var back strings.Builder
	require.NoError(t, storage.Read(t.Context(), folder, stored, &back))
	assert.Equal(t, data, back.String())

	// The agent can't read all of it.
	fb.data = func() io.Reader { return brokenReader{strings.NewReader(data)} }
	file, err = client.Backup(t.Context(), "Sales è", 1)
	require.NoError(t, err)
	_, err = storage.Write(t.Context(), t.TempDir(), "a", storage.Zstd, file)
	require.ErrorContains(t, err, "disk è broken")
	require.NoError(t, file.Close())
	require.Eventually(t, func() bool { fb.mu.Lock(); defer fb.mu.Unlock(); return fb.closed == 2 }, 10*time.Second, time.Millisecond)
}

func TestKindsOfErrors(t *testing.T) {
	fb := &lockable{}
	client, listening := connected(t, fb)
	tests := []struct {
		err             error
		refused, noBase bool
	}{
		{errors.New("no space"), false, false},
		{firebird.ErrRefused, true, false},
		{firebird.ErrNoBase, true, true},
	}
	for _, tt := range tests {
		fb.err = tt.err
		file, err := client.Backup(t.Context(), "Sales è", 1)
		require.ErrorContains(t, err, tt.err.Error())
		assert.Nil(t, file)
		assert.Equal(t, tt.refused, firebird.Refused(err), tt.err)
		assert.Equal(t, tt.noBase, errors.Is(err, firebird.ErrNoBase), tt.err)
	}
	listening.Close()
	err := client.LockDatabase(t.Context(), "Sales è")
	require.Error(t, err)
	assert.False(t, firebird.Refused(err), "it may have locked the database")
}

func TestLocks(t *testing.T) {
	const database = "Sales è"
	fb := &lockable{data: func() io.Reader { return strings.NewReader("data") }}
	client, _ := connected(t, fb)
	read := func() error {
		d, err := client.Database(t.Context(), database)
		require.NoError(t, err)
		file, err := client.OpenDatabase(t.Context(), d)
		require.NoError(t, err)
		_, err = storage.Write(t.Context(), t.TempDir(), "a", storage.Zstd, file)
		return errors.Join(err, file.Close())
	}
	require.ErrorContains(t, read(), errNotLocked.Error())

	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, client.LockDatabase(ctx, database))
	cancel() // the lock outlives the context of the call
	require.NoError(t, read())
	assert.True(t, fb.isLocked())
	require.NoError(t, client.UnlockDatabase(t.Context(), database))
	assert.False(t, fb.isLocked())
	require.NoError(t, client.UnlockDatabase(t.Context(), database), "already unlocked")
	require.ErrorContains(t, read(), errNotLocked.Error())

	// The client goes away.
	require.NoError(t, client.LockDatabase(t.Context(), database))
	client.release(lockKey{"sales", database})
	require.Eventually(t, func() bool { return !fb.isLocked() }, 10*time.Second, time.Millisecond)

	// One that a killed agent left.
	require.NoError(t, fb.set(true))
	require.ErrorContains(t, read(), errNotLocked.Error(), "another one locked it")
	require.NoError(t, client.UnlockDatabase(t.Context(), database))
	assert.False(t, fb.isLocked())
	assert.Equal(t, 3, fb.locks)
}

// Someone else unlocks the database, and then locks it again: the agent must
// not end that lock.
func TestLostLock(t *testing.T) {
	const database = "Sales è"
	for _, unlock := range []bool{true, false} { // or the client goes away
		fb := &lockable{data: func() io.Reader { return strings.NewReader("data") }}
		client, listening := connected(t, fb)
		require.NoError(t, client.LockDatabase(t.Context(), database))
		fb.mu.Lock()
		fb.guid = "{C}"
		fb.mu.Unlock()
		if unlock {
			require.NoError(t, client.UnlockDatabase(t.Context(), database))
		}
		client.release(lockKey{"sales", database})
		listening.Close() // it waits for the requests
		assert.True(t, fb.isLocked(), "unlock: %t", unlock)
	}
}

// An answer without its end is not complete, whatever its status.
func TestIncompleteAnswer(t *testing.T) {
	client := &Client{address: "h:1"}
	client.http = &http.Client{Transport: direct{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(protocolHeader, protocol)
		_, err := io.WriteString(w, "data")
		assert.NoError(t, err)
	})}}
	file, err := client.Export(t.Context(), "Sales")
	require.NoError(t, err)
	_, err = file.Header()
	require.Error(t, err)
	_, err = storage.Write(t.Context(), t.TempDir(), "a", storage.None, file)
	require.ErrorIs(t, err, errIncomplete)
	require.NoError(t, file.Close())
}
