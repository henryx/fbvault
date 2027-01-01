package repo

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"math/rand/v2"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/lock"
)

type fakeFile struct {
	data    []byte
	written time.Time
}

// fakeServer has the files of an SFTP server in memory. Each client has its own
// fakeFiles.
type fakeServer struct {
	mu    sync.Mutex // protects files
	files map[string]fakeFile
}

func (s *fakeServer) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for name := range s.files {
		names = append(names, name)
	}
	return names
}

// fakeFiles is a client of a fakeServer.
type fakeFiles struct {
	server *fakeServer
	delay  func() time.Duration // of the request, and of its answer; nil: none

	mu       sync.Mutex // protects the fields below
	down     error
	loseLink bool // the next Link works, but its answer is lost
}

func (f *fakeFiles) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// do sends a request. The server runs it also if the client has given up.
func (f *fakeFiles) do(ctx context.Context, request func(files map[string]fakeFile) error) error {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if err := errors.Join(ctx.Err(), down); err != nil {
		return err
	}
	answer := make(chan error, 1)
	go func() {
		if f.delay != nil {
			time.Sleep(f.delay())
		}
		f.server.mu.Lock()
		err := request(f.server.files)
		f.server.mu.Unlock()
		if f.delay != nil {
			time.Sleep(f.delay())
		}
		answer <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-answer:
		return err
	}
}

func (f *fakeFiles) ModTimes(ctx context.Context, folder string) (map[string]time.Time, error) {
	times := make(map[string]time.Time)
	err := f.do(ctx, func(files map[string]fakeFile) error {
		for name, file := range files {
			if path.Dir(name) == folder {
				times[path.Base(name)] = file.written.Truncate(time.Second) // as SFTP
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return times, nil
}

func (f *fakeFiles) ReadFile(ctx context.Context, name string) (data []byte, err error) {
	got := make(chan []byte, 1)
	if err := f.do(ctx, func(files map[string]fakeFile) error {
		file, ok := files[name]
		if !ok {
			return fs.ErrNotExist
		}
		got <- bytes.Clone(file.data)
		return nil
	}); err != nil {
		return nil, err
	}
	return <-got, nil
}

func (f *fakeFiles) WriteNew(ctx context.Context, name string, data []byte) (time.Time, error) {
	got := make(chan time.Time, 1)
	if err := f.do(ctx, func(files map[string]fakeFile) error {
		if _, ok := files[name]; ok {
			return fs.ErrExist
		}
		now := time.Now()
		files[name] = fakeFile{bytes.Clone(data), now}
		got <- now.Truncate(time.Second)
		return nil
	}); err != nil {
		return time.Time{}, err
	}
	return <-got, nil
}

func (f *fakeFiles) Link(ctx context.Context, existing, name string) error {
	err := f.do(ctx, func(files map[string]fakeFile) error {
		file, ok := files[existing]
		if _, taken := files[name]; !ok || taken {
			return errors.New("failure") // the server says no more
		}
		files[name] = file
		return nil
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loseLink {
		f.loseLink = false
		return errors.New("connection lost")
	}
	return err
}

func (f *fakeFiles) Remove(ctx context.Context, name string) error {
	return f.do(ctx, func(files map[string]fakeFile) error {
		if _, ok := files[name]; !ok {
			return fs.ErrNotExist
		}
		delete(files, name)
		return nil
	})
}

func (f *fakeFiles) MkdirAll(ctx context.Context, _ string) error {
	return f.do(ctx, func(map[string]fakeFile) error { return nil })
}

func TestFolderLease(t *testing.T) {
	one, two := lock.Owner{Command: "backup", Host: "a", PID: 1}, lock.Owner{Command: "restore", Host: "b", PID: 2}
	setup := func(t *testing.T) (*fakeFiles, folderRegister, *lease, context.Context) {
		t.Helper()
		files := &fakeFiles{server: &fakeServer{files: make(map[string]fakeFile)}}
		r := folderRegister{files, "lock/fb01.lock"}
		held, err := takeLease(t.Context(), r, one, "")
		require.NoError(t, err)
		ctx, cancel := held.Guard(t.Context())
		t.Cleanup(cancel)
		return files, r, held.(*lease), ctx
	}
	free := func(t *testing.T, r register) {
		t.Helper()
		_, held, err := leaseHolder(t.Context(), r)
		require.NoError(t, err)
		assert.False(t, held)
		l, err := takeLease(t.Context(), r, two, "")
		require.NoError(t, err)
		require.NoError(t, l.Release(t.Context()))
	}
	run := func(name string, test func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
	}

	run("held", func(t *testing.T) {
		files, r, held, ctx := setup(t)
		// Not during a renewal: the release would interrupt it, and its file stay
		// until a later command deletes it.
		time.Sleep(5*time.Hour + time.Second)
		_, err := takeLease(t.Context(), r, two, "")
		require.ErrorIs(t, err, lock.ErrLocked)
		owner, isHeld, err := leaseHolder(t.Context(), r)
		require.NoError(t, err)
		assert.True(t, isHeld)
		assert.Equal(t, one, owner)
		require.NoError(t, ctx.Err())
		assert.Less(t, len(files.server.names()), 50, "the old files are deleted")
		done, cancel := context.WithCancel(t.Context())
		cancel()
		require.NoError(t, held.Release(done), "also after a cancellation")
		free(t, r)
		for _, name := range files.server.names() {
			assert.NotContains(t, name, versionTemp)
		}
	})
	run("owner killed", func(t *testing.T) {
		_, r, held, _ := setup(t)
		held.end()
		time.Sleep(leaseTime - 2*time.Second)
		_, err := takeLease(t.Context(), r, two, "")
		require.ErrorIs(t, err, lock.ErrLocked)
		time.Sleep(3 * time.Second)
		free(t, r)
	})
	run("server down for a short time", func(t *testing.T) {
		files, r, held, ctx := setup(t)
		time.Sleep(leaseRenew - time.Second)
		files.set(func() { files.down = errors.New("down") })
		time.Sleep(20 * time.Second)
		files.set(func() { files.down = nil })
		time.Sleep(time.Hour)
		require.NoError(t, ctx.Err())
		require.NoError(t, held.Release(t.Context()))
		free(t, r)
	})
	run("server down", func(t *testing.T) {
		files, r, held, ctx := setup(t)
		files.set(func() { files.down = errors.New("down") })
		start := time.Now()
		<-ctx.Done()
		require.ErrorIs(t, context.Cause(ctx), ErrLostLock)
		assert.LessOrEqual(t, time.Since(start), leaseSafe)
		files.set(func() { files.down = nil })
		require.ErrorIs(t, held.Release(t.Context()), ErrLostLock)
		time.Sleep(leaseTime)
		free(t, r)
	})
	run("answers lost", func(t *testing.T) {
		files, r, held, ctx := setup(t)
		for range 20 {
			files.set(func() { files.loseLink = true })
			time.Sleep(leaseRenew)
		}
		require.NoError(t, ctx.Err())
		files.set(func() { files.loseLink = true })
		require.NoError(t, held.Release(t.Context()))
		files.set(func() { files.loseLink = true })
		free(t, r)
	})
	run("no hard links", func(t *testing.T) {
		files, r, held, _ := setup(t)
		require.NoError(t, held.Release(t.Context()))
		_, err := folderRegister{noLinks{files}, r.folder}.write(t.Context(), nil, "")
		require.ErrorContains(t, err, "hard links")
		require.NotErrorIs(t, err, errChanged)
	})
	run("asked to stop", func(t *testing.T) {
		_, r, held, ctx := setup(t)
		token, err := askLeaseToStop(t.Context(), r)
		require.NoError(t, err)
		assert.Equal(t, held.content.Token, token)
		time.Sleep(leaseRenew + time.Second)
		require.ErrorIs(t, context.Cause(ctx), ErrStopped)
		time.Sleep(time.Hour)
		_, err = takeLease(t.Context(), r, two, "")
		require.ErrorIs(t, err, lock.ErrLocked, "it is cleaning up")
		require.NoError(t, held.Release(t.Context()), "it still had the lock")
		token, err = askLeaseToStop(t.Context(), r)
		require.NoError(t, err)
		assert.Empty(t, token)
	})
	run("evicted", func(t *testing.T) {
		_, r, held, ctx := setup(t)
		_, err := takeLease(t.Context(), r, two, "another")
		require.ErrorIs(t, err, lock.ErrLocked)
		taken, err := takeLease(t.Context(), r, two, held.content.Token)
		require.NoError(t, err)
		time.Sleep(leaseRenew + time.Second)
		require.ErrorIs(t, context.Cause(ctx), ErrLostLock)
		require.ErrorIs(t, held.Release(t.Context()), ErrLostLock)
		owner, _, err := leaseHolder(t.Context(), r)
		require.NoError(t, err)
		assert.Equal(t, two, owner, "it doesn't release the lock of the other")
		require.NoError(t, taken.Release(t.Context()))
	})
	run("content lost in a crash of the server", func(t *testing.T) {
		files, r, held, _ := setup(t)
		held.end()
		files.server.mu.Lock()
		name := path.Join(r.folder, "1")
		files.server.files[name] = fakeFile{nil, files.server.files[name].written}
		files.server.mu.Unlock()
		_, err := takeLease(t.Context(), r, two, "")
		require.ErrorIs(t, err, lock.ErrLocked, "it may be held")
		time.Sleep(leaseTime + 2*time.Second)
		free(t, r)
	})
}

type noLinks struct{ *fakeFiles }

func (noLinks) Link(context.Context, string, string) error { return errors.New("failure") }

// TestFolderLeaseExclusive lets many commands take a lock again and again, with
// a server that is often slow and at times very slow, also after the command has
// given up. Some commands are killed. Two never have the lock together.
func TestFolderLeaseExclusive(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				server := &fakeServer{files: make(map[string]fakeFile)}
				var mu sync.Mutex // protects the variables below
				random := rand.New(rand.NewPCG(seed, 0))
				working, taken, killed := 0, 0, 0
				chance := func(n int) int {
					mu.Lock()
					defer mu.Unlock()
					return random.IntN(n)
				}
				delay := func() time.Duration {
					switch n := chance(1000); {
					case n < 3:
						return time.Duration(chance(200)) * time.Second
					case n < 50:
						return time.Duration(chance(20)) * time.Second
					default:
						return time.Duration(chance(300)) * time.Millisecond
					}
				}
				end := time.Now().Add(2 * time.Hour)
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(func() {
						for time.Now().Before(end) {
							r := folderRegister{&fakeFiles{server: server, delay: delay}, "lock"}
							held, err := takeLease(t.Context(), r, lock.Owner{}, "")
							if err != nil {
								time.Sleep(time.Duration(chance(20000)) * time.Millisecond)
								continue
							}
							ctx, cancel := held.Guard(t.Context())
							mu.Lock()
							working++
							taken++
							if working > 1 {
								t.Error("two commands have the lock")
							}
							mu.Unlock()
							select {
							case <-ctx.Done():
							case <-time.After(time.Duration(chance(90)) * time.Second):
							}
							mu.Lock()
							working--
							mu.Unlock()
							cancel()
							if chance(4) == 0 {
								held.(*lease).end()
								<-held.(*lease).ended
								mu.Lock()
								killed++
								mu.Unlock()
							} else if err := held.Release(t.Context()); err != nil {
								assert.NotErrorIs(t, err, errChanged)
							}
							time.Sleep(time.Duration(chance(5000)) * time.Millisecond)
						}
					})
				}
				wg.Wait()
				time.Sleep(time.Hour) // the late requests end
				assert.Greater(t, taken, 20)
				assert.Positive(t, killed)
				for _, name := range server.names() {
					assert.False(t, strings.HasSuffix(name, "/0"))
				}
			})
		})
	}
}
