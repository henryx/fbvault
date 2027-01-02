package local

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

const token = "0123456789abcdef"

// fakeServer sees the spool folder at /server, and the tests at local.
type fakeServer struct {
	Server
	local    string
	err      error
	restored []string
}

func (s *fakeServer) Backup(_ context.Context, _, file string, _ int) error {
	path := filepath.Join(s.local, filepath.Base(file))
	return errors.Join(os.WriteFile(path, firebird.SmallestBackup(token), 0o600), s.err)
}

func (s *fakeServer) Restore(_ context.Context, _ string, backups ...string) error {
	s.restored = backups
	return s.err
}

func newFirebird(t *testing.T) (*Firebird, *fakeServer) {
	t.Helper()
	server := &fakeServer{local: t.TempDir()}
	cfg := &config.Config{Stanza: "fb01", SpoolPath: "/server", SpoolLocalPath: server.local}
	return New(slog.New(slog.DiscardHandler), cfg, server), server
}

func assertEmpty(t *testing.T, folder string) {
	t.Helper()
	left, err := os.ReadDir(folder)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestBackup(t *testing.T) {
	fb, server := newFirebird(t)
	file, err := fb.Backup(t.Context(), "Sales", 0)
	require.NoError(t, err)
	header, err := file.Header()
	require.NoError(t, err)
	assert.NotEmpty(t, header.GUID)
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, firebird.SmallestBackup(token), data, "from the start, also after Header")
	require.NoError(t, file.Close())
	assertEmpty(t, server.local)

	server.err = errors.New("disk full")
	_, err = fb.Backup(t.Context(), "Sales", 0)
	require.ErrorIs(t, err, server.err)
	assertEmpty(t, server.local)
}

func TestReceiveAndRestore(t *testing.T) {
	fb, server := newFirebird(t)
	name, err := fb.Receive(t.Context(), false, func(w io.Writer) error {
		_, err := w.Write(firebird.SmallestBackup(token))
		return err
	})
	require.NoError(t, err)
	header, err := fb.Header(t.Context(), name)
	require.NoError(t, err)
	assert.NotEmpty(t, header.GUID)
	require.NoError(t, fb.Restore(t.Context(), "Sales", name))
	assert.Equal(t, []string{"/server/" + name}, server.restored)
	require.NoError(t, fb.Discard(t.Context(), name))
	assertEmpty(t, server.local)

	damaged := errors.New("damaged")
	_, err = fb.Receive(t.Context(), false, func(w io.Writer) error {
		_, err := w.Write([]byte("part"))
		return errors.Join(err, damaged)
	})
	require.ErrorIs(t, err, damaged)
	assertEmpty(t, server.local)
}

// An agent can clean for a command while it works for another one, with another
// repository.
func TestCleanKeepsFilesInUse(t *testing.T) {
	fb, server := newFirebird(t)
	files := func() int {
		t.Helper()
		entries, err := filepath.Glob(filepath.Join(server.local, "fbvault-*"))
		require.NoError(t, err)
		return len(entries)
	}
	clean := func() { t.Helper(); require.NoError(t, fb.Clean(t.Context())) }
	write := func(w io.Writer) error {
		clean() // while the backup arrives
		_, err := w.Write(firebird.SmallestBackup(token))
		return err
	}
	name, err := fb.Receive(t.Context(), false, write)
	require.NoError(t, err)
	backup, err := fb.Backup(t.Context(), "Sales", 0)
	require.NoError(t, err)
	left := filepath.Join(server.local, "fbvault-fb01-LEFT.nbk")
	require.NoError(t, os.WriteFile(left, nil, 0o600))
	clean()
	assert.NoFileExists(t, left)
	assert.Equal(t, 2, files())
	_, err = fb.Header(t.Context(), name)
	require.NoError(t, err)

	require.NoError(t, backup.Close())
	require.NoError(t, fb.Discard(t.Context(), name))
	assertEmpty(t, server.local)

	// One that could not be deleted is not in use any more.
	if os.Getuid() == 0 {
		return // root can delete it
	}
	name, err = fb.Receive(t.Context(), false, write)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(server.local, 0o500)) //nolint:gosec // a folder
	err = fb.Discard(t.Context(), name)
	require.NoError(t, os.Chmod(server.local, 0o700)) //nolint:gosec // a folder
	require.Error(t, err)
	clean()
	assertEmpty(t, server.local)
}

// Another process, whose command has another repository, and so another lock of
// the stanza.
func TestCleanOfAnotherProcess(t *testing.T) {
	first, server := newFirebird(t)
	second := New(slog.New(slog.DiscardHandler), first.cfg, server)
	receive := func(fb *Firebird) string {
		t.Helper()
		name, err := fb.Receive(t.Context(), false, func(w io.Writer) error {
			_, err := w.Write(firebird.SmallestBackup(token))
			return err
		})
		require.NoError(t, err)
		return name
	}
	name, other := receive(first), receive(second)
	require.NoError(t, second.Clean(t.Context()))
	_, err := first.Header(t.Context(), name)
	require.NoError(t, err)
	require.NoError(t, second.Discard(t.Context(), other))
	require.NoError(t, second.Clean(t.Context()))
	_, err = first.Header(t.Context(), name)
	require.NoError(t, err)

	// A stanza whose name starts with that of this one.
	longer := filepath.Join(server.local, ".fbvault-fb01-b-TOKEN.lock")
	require.NoError(t, os.WriteFile(longer, nil, 0o600))
	// The system releases the lock of a process that is killed.
	require.NoError(t, first.spool.inUse.held.Release())
	require.NoError(t, second.Clean(t.Context()))
	assert.FileExists(t, longer)
	require.NoError(t, os.Remove(longer))
	assertEmpty(t, server.local)
}

func TestFreeSpace(t *testing.T) {
	fb, server := newFirebird(t)
	free, known, err := fb.FreeSpace(t.Context())
	require.NoError(t, err)
	assert.True(t, known)
	assert.Positive(t, free)
	require.NoError(t, os.Remove(server.local))
	_, _, err = fb.FreeSpace(t.Context())
	require.ErrorContains(t, err, "spool-local-path")
}

func TestCleanCannotDelete(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can delete it")
	}
	fb, server := newFirebird(t)
	left := filepath.Join(server.local, ".fbvault-fb01-TOKEN.lock")
	require.NoError(t, os.WriteFile(left, nil, 0o600))
	require.NoError(t, os.Chmod(server.local, 0o500)) //nolint:gosec // a folder
	err := fb.Clean(t.Context())
	require.NoError(t, os.Chmod(server.local, 0o700)) //nolint:gosec // a folder
	require.ErrorIs(t, err, fs.ErrPermission)
	require.NoError(t, fb.Clean(t.Context()))
	assertEmpty(t, server.local)
}

func TestLocalDataPath(t *testing.T) {
	tests := []struct{ data, local, server, want string }{
		{"", "", "/srv/a.fdb", "/srv/a.fdb"},
		{"/srv/data", "/mnt", "/srv/data/x/a.fdb", "/mnt/x/a.fdb"},
		{"/srv/data/", "/mnt/", "/srv/data/a.fdb", "/mnt/a.fdb"},
		{"/", "/mnt", "/srv/a.fdb", "/mnt/srv/a.fdb"},
		{`C:\data`, "/mnt", `C:\data\x\a.fdb`, "/mnt/x/a.fdb"},
		{"/srv/data", "/mnt", "/srv/database/a.fdb", ""},
		{"/srv/data", "/mnt", "/other/a.fdb", ""},
	}
	for _, tt := range tests {
		got, err := localDataPath(&config.Config{DataPath: tt.data, DataLocalPath: tt.local}, tt.server)
		assert.Equal(t, tt.want, got)
		assert.Equal(t, tt.want == "", err != nil, tt.server)
	}
}

func TestServerPath(t *testing.T) {
	for folder, want := range map[string]string{
		"/srv/spool":  "/srv/spool/a.nbk",
		"/srv/spool/": "/srv/spool/a.nbk",
		`D:\spool`:    `D:\spool\a.nbk`,
		`D:\spool\`:   `D:\spool\a.nbk`,
		"D:/spool":    "D:/spool/a.nbk",
	} {
		assert.Equal(t, want, spool{server: folder}.serverPath("a.nbk"))
	}
}
