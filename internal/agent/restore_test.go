package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/firebird"
	"fbvault/internal/storage"
)

// spooled is a Firebird side with a spool folder. It is safe for concurrent use.
type spooled struct {
	Firebird
	mu       sync.Mutex // protects the fields below
	received int
	files    map[string]string
	limit    int      // of a file; 0 for none
	restored []string // the database and the data of the files
	free     int64    // 0: unknown
	freeErr  error
}

type limited struct {
	bytes.Buffer
	limit int
}

func (l *limited) Write(p []byte) (int, error) {
	if l.limit > 0 && l.Len()+len(p) > l.limit {
		return 0, errors.New("disk full")
	}
	return l.Buffer.Write(p)
}

func (s *spooled) Receive(_ context.Context, _ bool, write func(io.Writer) error) (string, error) {
	file := &limited{limit: s.limit}
	if err := write(file); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received++
	name := "file è" + strconv.Itoa(s.received)
	s.files[name] = file.String()
	return name, nil
}

func (s *spooled) Header(_ context.Context, name string) (firebird.BackupHeader, error) {
	return firebird.BackupHeader{GUID: name, MoreFiles: true}, nil
}

func (s *spooled) Restore(_ context.Context, database string, names ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restored = []string{database}
	for _, name := range names {
		s.restored = append(s.restored, s.files[name])
	}
	return nil
}

func (s *spooled) Import(ctx context.Context, database, name string) error {
	return s.Restore(ctx, "logical "+database, name)
}

func (s *spooled) Discard(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, name)
	return nil
}

func (s *spooled) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.files)
}

func writing(data string) func(io.Writer) error {
	return func(w io.Writer) error { _, err := io.Copy(w, strings.NewReader(data)); return err }
}

// random returns data that doesn't compress.
func random(size int) string {
	data := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{}).Read(data)
	return string(data)
}

func TestRestoreRequests(t *testing.T) {
	for _, compressType := range []string{storage.Zstd, storage.Gzip, storage.None} {
		t.Run(compressType, func(t *testing.T) {
			fb := &spooled{files: map[string]string{}}
			client, _ := connected(t, fb)
			client.compressType = compressType
			require.NoError(t, client.AllowsRestores(t.Context()))
			full := random(3 << 20)
			ctx, cancel := context.WithCancel(t.Context())
			first, err := client.Receive(ctx, false, writing(full))
			require.NoError(t, err)
			cancel() // the agent keeps the backup longer than the call
			second, err := client.Receive(t.Context(), false, writing(""))
			require.NoError(t, err)
			header, err := client.Header(t.Context(), first)
			require.NoError(t, err)
			assert.Equal(t, firebird.BackupHeader{GUID: first, MoreFiles: true}, header)

			require.NoError(t, client.Restore(t.Context(), "/data/è.fdb", first, second))
			assert.Equal(t, []string{"/data/è.fdb", full, ""}, fb.restored)
			require.NoError(t, client.Import(t.Context(), "Sales", second))
			assert.Equal(t, []string{"logical Sales", ""}, fb.restored)

			require.NoError(t, client.Discard(t.Context(), first))
			assert.Equal(t, 1, fb.count())
			require.NoError(t, client.Discard(t.Context(), first), "already deleted")
			require.ErrorContains(t, client.Restore(t.Context(), "x", first, second), errNoBackup.Error())
			// The client goes away.
			client.release(backupKey{"sales", second})
			require.Eventually(t, func() bool { return fb.count() == 0 }, 10*time.Second, time.Millisecond)
		})
	}
}

func (s *spooled) FreeSpace(context.Context) (int64, bool, error) {
	return s.free, s.free > 0, s.freeErr
}

func TestFreeSpace(t *testing.T) {
	fb := &spooled{free: 1 << 40}
	client, _ := connected(t, fb)
	check := func(want int64, wantKnown bool) {
		t.Helper()
		free, known, err := client.FreeSpace(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, free)
		assert.Equal(t, wantKnown, known)
	}
	check(1<<40, true)
	fb.free = 0
	check(0, false)
	fb.freeErr = errors.New("no folder")
	_, _, err := client.FreeSpace(t.Context())
	require.ErrorContains(t, err, "no folder")
	client.stanza = "locked"
	_, _, err = client.FreeSpace(t.Context())
	require.ErrorContains(t, err, "allow-restore = true")
}

// otherPath sends the requests to a path that the agent doesn't know.
type otherPath struct{ http.RoundTripper }

func (o otherPath) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Path = "/nosuch"
	return o.RoundTripper.RoundTrip(r)
}

// An agent of an earlier version doesn't know the request.
func TestFreeSpaceOfOldAgent(t *testing.T) {
	client, _ := connected(t, &spooled{free: 1 << 40})
	client.http.Transport = otherPath{client.http.Transport}
	_, known, err := client.FreeSpace(t.Context())
	require.NoError(t, err)
	assert.False(t, known)
}

func TestRestoreRefusals(t *testing.T) {
	fb := &spooled{files: map[string]string{"another": "x"}}
	client, _ := connected(t, fb)
	require.ErrorContains(t, client.Restore(t.Context(), "x", "another"), errNoBackup.Error(), "a file that it didn't receive")
	require.ErrorContains(t, client.Restore(t.Context(), "x"), errNames.Error())
	_, err := client.Header(t.Context(), "another")
	require.ErrorContains(t, err, errNoBackup.Error())
	require.NoError(t, client.Discard(t.Context(), "another"))
	assert.Equal(t, 1, fb.count(), "not deleted")

	// Without allow-restore, each request is refused.
	client.stanza = "locked"
	_, err = client.Receive(t.Context(), false, writing(random(8<<20)))
	for _, err := range []error{err, client.AllowsRestores(t.Context()), client.Restore(t.Context(), "x", "another"), client.Discard(t.Context(), "another")} {
		require.ErrorContains(t, err, "allow-restore = true")
	}
	assert.Zero(t, fb.received)
	assert.Nil(t, fb.restored)
}

func TestReceiveErrors(t *testing.T) {
	fb := &spooled{files: map[string]string{}}
	client, _ := connected(t, fb)
	damaged := errors.New("the checksum is wrong")
	for _, size := range []int{0, 10, 8 << 20} {
		_, err := client.Receive(t.Context(), false, func(w io.Writer) error {
			return errors.Join(writing(random(size))(w), damaged)
		})
		require.ErrorIs(t, err, damaged)
	}

	fb.limit = 1 << 20
	_, err := client.Receive(t.Context(), false, writing(random(64<<20)))
	require.ErrorContains(t, err, "disk full")
	fb.limit = 0

	ctx, cancel := context.WithCancel(t.Context())
	_, err = client.Receive(ctx, false, func(w io.Writer) error {
		cancel()
		return writing(random(8 << 20))(w)
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, fb.count())
	assert.Zero(t, fb.received)
	assert.Empty(t, client.held)

	// It asks an agent that is gone only once.
	client.http.CloseIdleConnections()
	client.address = "localhost:1"
	require.Error(t, client.Discard(t.Context(), "a"))
	require.NoError(t, client.Discard(t.Context(), "b"))
}
