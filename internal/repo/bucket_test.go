package repo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/lock"
	"fbvault/internal/s3"
	"fbvault/internal/storage"
)

type fakeObject struct {
	data    []byte
	etag    string
	written time.Time
}

// fakeBucket is a bucket in memory. It is safe for concurrent use.
type fakeBucket struct {
	mu      sync.Mutex // protects the fields below
	objects map[string]fakeObject
	writes  int
	aborted []string
	down    error                  // the error of each request
	put     func(key string) error // called before a write
	losePut bool                   // the next Put writes, but its answer is lost and it is sent again
	reads   int                    // the calls of Get and List

	latency time.Duration // of Get and List; set it before they are called
}

// wait waits for the latency of a read, and counts it.
func (f *fakeBucket) wait() {
	time.Sleep(f.latency)
	f.set(func() { f.reads++ })
}

func newFakeBucket() *fakeBucket { return &fakeBucket{objects: make(map[string]fakeObject)} }

func (f *fakeBucket) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeBucket) check(ctx context.Context, key string, c s3.Condition) error {
	if err := errors.Join(ctx.Err(), f.down); err != nil {
		return err
	}
	o, ok := f.objects[key]
	switch {
	case c.Missing && ok, c.ETag != "" && ok && c.ETag != o.etag:
		return &s3.Error{Status: 412}
	case c.ETag != "" && !ok:
		return &s3.Error{Status: 404}
	}
	return nil
}

func (f *fakeBucket) Put(ctx context.Context, key string, data []byte, c s3.Condition) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx, key, c); err != nil {
		return "", err
	}
	if f.put != nil {
		if err := f.put(key); err != nil {
			return "", err
		}
	}
	f.writes++
	etag := strconv.Itoa(f.writes)
	f.objects[key] = fakeObject{bytes.Clone(data), etag, time.Now()}
	if f.losePut {
		f.losePut = false
		return etag, f.check(ctx, key, c)
	}
	return etag, nil
}

// slowBucket is a fakeBucket that answers a Put after each duration in answer.
type slowBucket struct {
	*fakeBucket
	answer chan time.Duration
}

func (s slowBucket) Put(ctx context.Context, key string, data []byte, c s3.Condition) (string, error) {
	etag, err := s.fakeBucket.Put(ctx, key, data, c)
	select {
	case wait := <-s.answer:
		time.Sleep(wait)
	default:
	}
	return etag, err
}

func (f *fakeBucket) Get(ctx context.Context, key string) ([]byte, s3.Object, error) {
	f.wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx, key, s3.Condition{}); err != nil {
		return nil, s3.Object{}, err
	}
	o, ok := f.objects[key]
	if !ok {
		return nil, s3.Object{}, &s3.Error{Status: 404}
	}
	return bytes.Clone(o.data), s3.Object{ETag: o.etag, Age: time.Since(o.written)}, nil
}

func (f *fakeBucket) Open(ctx context.Context, key string) (io.ReadCloser, s3.Object, error) {
	data, o, err := f.Get(ctx, key)
	return io.NopCloser(bytes.NewReader(data)), o, err
}

func (f *fakeBucket) Delete(ctx context.Context, key string, c s3.Condition) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx, key, c); err != nil {
		return err
	}
	delete(f.objects, key)
	return nil
}

func (f *fakeBucket) List(ctx context.Context, prefix, delimiter string) (keys, folders []string, err error) {
	f.wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.check(ctx, "", s3.Condition{}); err != nil {
		return nil, nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(f.objects)) {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		if i := strings.Index(rest, "/"); delimiter != "" && i >= 0 {
			if folder := prefix + rest[:i+1]; !slices.Contains(folders, folder) {
				folders = append(folders, folder)
			}
			continue
		}
		keys = append(keys, key)
	}
	return keys, folders, nil
}

func (f *fakeBucket) Upload(ctx context.Context, key string, src io.Reader) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	_, err = f.Put(ctx, key, data, s3.Condition{})
	return err
}

func (f *fakeBucket) AbortUploads(_ context.Context, prefix string) error {
	f.set(func() { f.aborted = append(f.aborted, prefix) })
	return nil
}

func (f *fakeBucket) URL(key string) string { return "s3://b/" + key }

func (f *fakeBucket) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.objects))
}

func inFakeBucket(prefix string) (*Repo, *fakeBucket) {
	b := newFakeBucket()
	return &Repo{store: newBucketStore(b, prefix)}, b
}

func TestBucketBackups(t *testing.T) {
	ctx := t.Context()
	r, b := inFakeBucket("/fbvault/")
	exists, err := r.StanzaExists(ctx, "fb01")
	require.NoError(t, err)
	assert.False(t, exists)
	require.NoError(t, r.CreateStanza(ctx, "fb01"))
	exists, err = r.StanzaExists(ctx, "fb01")
	require.NoError(t, err)
	assert.True(t, exists)
	all, err := r.AllBackups(ctx, "fb01")
	require.NoError(t, err)
	assert.Empty(t, all)

	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	for i, database := range []string{"Sales", "/data/a b.fdb", "Sales"} {
		for _, compress := range []string{storage.None, storage.Zstd, storage.Gzip}[i : i+1] {
			at := start.Add(time.Duration(i) * time.Hour)
			_, err := r.Add(ctx, "fb01", Backup{ID: NewID(Physical, Full, at, ""), Database: database, Type: Full, Start: at}, compress, strings.NewReader("data of "+database))
			require.NoError(t, err)
		}
	}
	all, err = r.AllBackups(ctx, "fb01")
	require.NoError(t, err)
	assert.Len(t, all, 3)
	sales, err := r.Backups(ctx, "fb01", "Sales")
	require.NoError(t, err)
	assert.Equal(t, []string{"20261217-150000F", "20261217-170000F"}, ids(sales))
	assert.Equal(t, "s3://b/fbvault/backup/fb01/Sales/20261217-170000F/database.nbk.gz", r.DataPath("fb01", sales[1]))
	var data strings.Builder
	require.NoError(t, r.Read(ctx, "fb01", sales[1], &data))
	assert.Equal(t, "data of Sales", data.String())

	key := "fbvault/backup/fb01/Sales/20261217-170000F/"
	b.set(func() { b.objects[key+"database.nbk.gz"] = fakeObject{data: []byte("damaged")} })
	require.ErrorIs(t, r.Read(ctx, "fb01", sales[1], io.Discard), storage.ErrChecksum)
	b.set(func() { b.objects[key+infoFile] = fakeObject{} })
	_, err = r.Backups(ctx, "fb01", "Sales")
	require.Len(t, DamagedIn(err), 1)
	assert.Equal(t, "s3://b/"+key+infoFile, DamagedIn(err)[0].Path)

	for _, sold := range sales {
		require.NoError(t, r.Delete(ctx, "fb01", sold))
		exists, err := r.BackupExists(ctx, "fb01", sold)
		require.NoError(t, err)
		assert.False(t, exists)
	}
	for _, k := range b.keys() {
		assert.NotContains(t, k, "Sales")
	}
}

func TestBucketAddFails(t *testing.T) {
	broken := errors.New("broken")
	tests := []struct {
		name  string
		src   io.Reader
		check error
		put   func(key string) error
	}{
		{"source", iotest.ErrReader(broken), nil, nil},
		{"check", strings.NewReader("data"), broken, nil},
		{"data", strings.NewReader("data"), nil, func(key string) error {
			if strings.Contains(key, "database.") {
				return broken
			}
			return nil
		}},
		{"description", strings.NewReader("data"), nil, func(key string) error {
			if strings.HasSuffix(key, infoFile) {
				return broken
			}
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, b := inFakeBucket("")
			b.put = tt.put
			_, err := r.AddIf(t.Context(), "fb01", Backup{ID: "1F", Database: "Sales"}, storage.Zstd, tt.src, func() error { return tt.check })
			require.ErrorIs(t, err, broken)
			assert.Empty(t, b.keys())
		})
	}
}

// A killed command left the data of a backup, and parts of an upload.
func TestBucketIncomplete(t *testing.T) {
	r, b := inFakeBucket("")
	const folder = "backup/fb01/Sales/"
	b.objects[folder+"1F/database.nbk"] = fakeObject{}
	b.objects[folder+"mine.txt"] = fakeObject{}
	b.objects[folder+"mine/file"] = fakeObject{}
	backups, err := r.Backups(t.Context(), "fb01", "Sales")
	require.NoError(t, err)
	assert.Empty(t, backups, "it is not damaged")
	_, err = r.Add(t.Context(), "fb01", Backup{ID: "2F", Database: "Sales"}, storage.None, strings.NewReader("data"))
	require.NoError(t, err)
	assert.Equal(t, []string{folder + "2F/backup.json", folder + "2F/database.nbk", folder + "mine.txt", folder + "mine/file"}, b.keys())
	assert.Equal(t, []string{folder}, b.aborted)
}

func TestBucketJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		r, _ := inFakeBucket("")
		first, err := r.StartJob(ctx, "fb01", "backup", "Sales")
		require.NoError(t, err)
		time.Sleep(10 * time.Minute)
		state := func() []string {
			jobs, err := r.Jobs(ctx, "fb01")
			require.NoError(t, err)
			var states []string
			for _, j := range jobs {
				states = append(states, j.State)
			}
			return states
		}
		assert.Equal(t, []string{Running}, state(), "it renews its lock")
		jobs, err := r.Jobs(ctx, "fb01")
		require.NoError(t, err)
		require.NoError(t, r.RequestCancel(ctx, "fb01", jobs[0]))
		requested, err := first.CancelRequested(ctx)
		require.NoError(t, err)
		assert.True(t, requested)
		require.NoError(t, first.Finish(ctx, Completed, ""))
		assert.Equal(t, []string{Completed}, state())

		time.Sleep(time.Second)
		killed, err := r.StartJob(ctx, "fb01", "backup", "Sales")
		require.NoError(t, err)
		killed.lock.(*lease).end()
		assert.Equal(t, []string{Running, Completed}, state(), "nobody can know yet")
		// The owner of the lock of the stanza knows.
		next, err := r.StartJob(ctx, "fb01", "backup", "Sales")
		require.NoError(t, err)
		require.NoError(t, next.Finish(ctx, Completed, ""))
		killed, err = r.StartJob(ctx, "fb01", "backup", "Sales")
		require.NoError(t, err)
		killed.lock.(*lease).end()
		assert.Contains(t, state(), Running)
		require.NoError(t, r.ForgetRunning(ctx, "fb01"))
		assert.NotContains(t, state(), Running)
		time.Sleep(time.Second)
		killed, err = r.StartJob(ctx, "fb01", "backup", "Sales")
		require.NoError(t, err)
		killed.lock.(*lease).end()
		time.Sleep(leaseTime + time.Second)
		assert.NotContains(t, state(), Running)
	})
}

// measure returns how many reads do makes, and how many of them in a row.
func (f *fakeBucket) measure(do func()) (reads, inARow int) {
	f.latency = 50 * time.Millisecond
	defer func() { f.latency = 0 }()
	f.set(func() { f.reads = 0 })
	start := time.Now()
	do()
	f.set(func() { reads = f.reads })
	return reads, int(time.Since(start) / f.latency)
}

func TestBucketJobsReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		r, b := inFakeBucket("")
		var running *RunningJob
		for i := range keptJobs {
			j, err := r.StartJob(ctx, "fb01", "backup", "Sales")
			require.NoError(t, err)
			if i == keptJobs-1 {
				running = j
				break
			}
			require.NoError(t, j.Finish(ctx, Completed, ""))
			time.Sleep(time.Millisecond)
		}
		var jobs []Job
		var err error
		reads, inARow := b.measure(func() { jobs, err = r.Jobs(ctx, "fb01") })
		require.NoError(t, err)
		require.Len(t, jobs, keptJobs)
		assert.Equal(t, Running, jobs[0].State)
		// The list and the records; the lock; the list again and the running one.
		assert.Equal(t, 1+keptJobs+1+2, reads)
		assert.Equal(t, 1+3+1+2, inARow, "the records are read together")
		reads, _ = b.measure(func() { _, err = r.Refresh(ctx, "fb01", jobs[0]) })
		require.NoError(t, err)
		assert.Equal(t, 2, reads, "its record and the lock")
		require.NoError(t, running.Finish(ctx, Completed, ""))
		reads, inARow = b.measure(func() { _, err = r.Jobs(ctx, "fb01") })
		require.NoError(t, err)
		assert.Equal(t, []int{1 + keptJobs, 4}, []int{reads, inARow})
	})
}

func TestLease(t *testing.T) {
	one, two := lock.Owner{Command: "backup", Host: "a", PID: 1}, lock.Owner{Command: "restore", Host: "b", PID: 2}
	setup := func(t *testing.T) (*Repo, *fakeBucket, *lease, context.Context) {
		t.Helper()
		r, b := inFakeBucket("")
		held, err := r.AcquireLock(t.Context(), "fb01", one)
		require.NoError(t, err)
		ctx, cancel := held.Guard(t.Context())
		t.Cleanup(cancel)
		return r, b, held.(*lease), ctx
	}
	free := func(t *testing.T, r *Repo) {
		t.Helper()
		held, err := r.AcquireLock(t.Context(), "fb01", two)
		require.NoError(t, err)
		require.NoError(t, held.Release(t.Context()))
	}
	run := func(name string, test func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
	}

	run("held", func(t *testing.T) {
		r, b, held, ctx := setup(t)
		time.Sleep(time.Hour)
		_, err := r.AcquireLock(t.Context(), "fb01", two)
		require.ErrorIs(t, err, lock.ErrLocked)
		owner, err := r.LockOwner(t.Context(), "fb01")
		require.NoError(t, err)
		assert.Equal(t, one, owner)
		require.NoError(t, ctx.Err())
		done, cancel := context.WithCancel(t.Context())
		cancel()
		require.NoError(t, held.Release(done), "also after a cancellation")
		assert.Empty(t, b.keys())
		free(t, r)
	})
	run("owner killed", func(t *testing.T) {
		r, _, held, _ := setup(t)
		held.end()
		time.Sleep(leaseTime - time.Second)
		_, err := r.AcquireLock(t.Context(), "fb01", two)
		require.ErrorIs(t, err, lock.ErrLocked)
		time.Sleep(2 * time.Second)
		free(t, r)
	})
	run("server down for a short time", func(t *testing.T) {
		r, b, held, ctx := setup(t)
		time.Sleep(leaseRenew - time.Second)
		b.set(func() { b.down = errors.New("down") })
		time.Sleep(20 * time.Second)
		b.set(func() { b.down = nil })
		time.Sleep(time.Hour)
		require.NoError(t, ctx.Err())
		require.NoError(t, held.Release(t.Context()))
		free(t, r)
	})
	run("server down", func(t *testing.T) {
		r, b, held, ctx := setup(t)
		b.set(func() { b.down = errors.New("down") })
		start := time.Now()
		<-ctx.Done()
		require.ErrorIs(t, context.Cause(ctx), ErrLostLock)
		// Before another command can take the lock.
		assert.LessOrEqual(t, time.Since(start), leaseSafe)
		b.set(func() { b.down = nil })
		require.ErrorIs(t, held.Release(t.Context()), ErrLostLock)
		time.Sleep(leaseTime)
		free(t, r)
	})
	run("answer lost", func(t *testing.T) {
		r, b := inFakeBucket("")
		b.losePut = true
		held, err := r.AcquireLock(t.Context(), "fb01", one)
		require.NoError(t, err, "it is its own")
		ctx, cancel := held.Guard(t.Context())
		defer cancel()
		b.set(func() { b.losePut = true })
		time.Sleep(time.Hour)
		require.NoError(t, ctx.Err())
		require.NoError(t, held.Release(t.Context()))
		assert.Empty(t, b.keys())
	})
	run("slow to take", func(t *testing.T) {
		// The answer comes when the lock has expired, and another command has it.
		r, b := inFakeBucket("")
		slow := slowBucket{b, make(chan time.Duration, 1)}
		slow.answer <- leaseTime + 10*time.Second
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, err := (&Repo{store: newBucketStore(slow, "")}).AcquireLock(t.Context(), "fb01", one)
			assert.ErrorIs(t, err, lock.ErrLocked)
		}()
		time.Sleep(leaseTime + 2*time.Second)
		held, err := r.AcquireLock(t.Context(), "fb01", two)
		require.NoError(t, err)
		<-done
		require.NoError(t, held.Release(t.Context()))
	})
	run("asked to stop", func(t *testing.T) {
		r, b, held, ctx := setup(t)
		token, err := r.AskToStop(t.Context(), "fb01")
		require.NoError(t, err)
		assert.Equal(t, held.content.Token, token)
		time.Sleep(leaseRenew + time.Second)
		require.ErrorIs(t, context.Cause(ctx), ErrStopped)
		time.Sleep(time.Hour)
		_, err = r.AcquireLock(t.Context(), "fb01", two)
		require.ErrorIs(t, err, lock.ErrLocked, "it is cleaning up")
		require.NoError(t, held.Release(t.Context()), "it still had the lock")
		assert.Empty(t, b.keys())
		token, err = r.AskToStop(t.Context(), "fb01")
		require.NoError(t, err)
		assert.Empty(t, token)
	})
	run("evicted", func(t *testing.T) {
		r, _, held, ctx := setup(t)
		_, err := r.EvictLock(t.Context(), "fb01", two, "another")
		require.ErrorIs(t, err, lock.ErrLocked)
		taken, err := r.EvictLock(t.Context(), "fb01", two, held.content.Token)
		require.NoError(t, err)
		time.Sleep(leaseRenew + time.Second)
		require.ErrorIs(t, context.Cause(ctx), ErrLostLock)
		require.ErrorIs(t, held.Release(t.Context()), ErrLostLock)
		owner, err := r.LockOwner(t.Context(), "fb01")
		require.NoError(t, err)
		assert.Equal(t, two, owner, "it doesn't release the lock of the other")
		require.NoError(t, taken.Release(t.Context()))
	})
	run("many at once", func(t *testing.T) {
		r, _ := inFakeBucket("")
		var wg sync.WaitGroup
		var mu sync.Mutex
		var got []Lock
		for range 20 {
			wg.Go(func() {
				held, err := r.AcquireLock(t.Context(), "fb01", one)
				if err != nil {
					assert.ErrorIs(t, err, lock.ErrLocked)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				got = append(got, held)
			})
		}
		wg.Wait()
		require.Len(t, got, 1)
		require.NoError(t, got[0].Release(t.Context()))
	})
}

// unreadableBucket fails to open the objects, or to read their data.
type unreadableBucket struct {
	*fakeBucket
	open, read error
}

func (u unreadableBucket) Open(ctx context.Context, key string) (io.ReadCloser, s3.Object, error) {
	if u.open != nil {
		return nil, s3.Object{}, u.open
	}
	_, o, err := u.fakeBucket.Open(ctx, key)
	return io.NopCloser(io.MultiReader(strings.NewReader("da"), iotest.ErrReader(u.read))), o, err
}

func TestBucketUnreadable(t *testing.T) {
	for _, compress := range []string{storage.None, storage.Zstd, storage.Gzip} {
		r, b := inFakeBucket("")
		added, err := r.Add(t.Context(), "fb01", Backup{ID: "1F", Database: "Sales"}, compress, strings.NewReader("data"))
		require.NoError(t, err)
		read := func(u unreadableBucket) error {
			u.fakeBucket = b
			return (&Repo{store: newBucketStore(u, "")}).Read(t.Context(), "fb01", added, io.Discard)
		}
		err = read(unreadableBucket{read: io.ErrUnexpectedEOF})
		require.ErrorIs(t, err, ErrUnreadable)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		refused := &s3.Error{Status: 403, Code: "InvalidObjectState"}
		err = read(unreadableBucket{open: refused})
		require.ErrorIs(t, err, ErrUnreadable)
		require.ErrorIs(t, err, refused)
		// These tell something of the backup.
		require.NotErrorIs(t, read(unreadableBucket{open: &s3.Error{Status: 404}}), ErrUnreadable)
		err = read(unreadableBucket{read: io.EOF})
		require.ErrorIs(t, err, storage.ErrChecksum)
		require.NotErrorIs(t, err, ErrUnreadable)
	}
}
