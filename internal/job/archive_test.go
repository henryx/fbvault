package job

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

// archiveServer has one database, whose file has guid1 while it is locked.
type archiveServer struct {
	fakeServer
	path      string
	locked    bool
	lockErr   error
	unlockErr error
	onLock    func()
	onState   func()
}

func newArchiveServer(t *testing.T) *archiveServer {
	t.Helper()
	s := &archiveServer{path: filepath.Join(t.TempDir(), "sales.fdb")}
	s.write(t, guid1)
	return s
}

func (s *archiveServer) write(t *testing.T, guid string) {
	t.Helper()
	require.NoError(t, os.WriteFile(s.path, checkPage(guid), 0o600))
}

func (s *archiveServer) Database(context.Context, string) (firebird.Database, error) {
	if s.onState != nil {
		s.onState()
	}
	return firebird.Database{Path: s.path, Locked: s.locked}, nil
}

func (s *archiveServer) LockDatabase(context.Context, string) error {
	s.locked = true
	if s.onLock != nil {
		s.onLock()
	}
	return s.lockErr
}

func (s *archiveServer) UnlockDatabase(ctx context.Context, _ string) error {
	if err := errors.Join(ctx.Err(), s.unlockErr); err != nil {
		return err
	}
	s.locked = false
	return nil
}

func archiveConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := backupConfig(t)
	cfg.Mode = repo.Archive
	return cfg
}

func TestArchive(t *testing.T) { withFakeTime(t, testArchive) }

func testArchive(t *testing.T) {
	cfg := archiveConfig(t)
	server := newArchiveServer(t)
	var logs bytes.Buffer
	run := func(ctx context.Context) error {
		logs.Reset()
		return Backup(ctx, slog.New(slog.NewTextHandler(&logs, nil)), cfg, onThisHost(cfg, server), "Sales", repo.Full)
	}
	marked := func() bool {
		t.Helper()
		_, marked, err := repo.New(cfg.RepoPath).Locked(t.Context(), cfg.Stanza, "Sales")
		require.NoError(t, err)
		return marked
	}
	require.NoError(t, run(t.Context()))
	assert.False(t, server.locked)
	assert.False(t, marked())
	require.Len(t, stored(t, cfg), 1)

	// Cancelled while it is locked.
	ctx, cancel := context.WithCancel(t.Context())
	server.onLock = cancel
	require.ErrorIs(t, run(ctx), context.Canceled)
	assert.False(t, server.locked)
	assert.False(t, marked())
	server.onLock = nil

	// The connection is lost at the unlock: the next backup unlocks it.
	server.unlockErr = errors.New("connection lost")
	err := run(t.Context())
	require.ErrorContains(t, err, "may still be locked")
	require.ErrorContains(t, err, "is stored")
	assert.True(t, marked())
	server.unlockErr = nil
	require.NoError(t, run(t.Context()))
	assert.Contains(t, logs.String(), "level=WARN")
	assert.False(t, marked())
	require.Len(t, stored(t, cfg), 3)

	// The connection is lost at the lock.
	server.lockErr = errors.New("connection lost")
	require.ErrorContains(t, run(t.Context()), "connection lost")
	assert.True(t, marked())
	server.lockErr = nil
	require.NoError(t, run(t.Context()))

	// Left locked, then unlocked, and locked by someone else.
	r := repo.New(cfg.RepoPath)
	require.NoError(t, r.MarkLocked(t.Context(), cfg.Stanza, "Sales", "{another}"))
	server.locked = true
	require.ErrorContains(t, run(t.Context()), "not by FBVault")
	assert.True(t, server.locked)
	assert.False(t, marked())

	// Left locked, and the file can't be read.
	require.NoError(t, r.MarkLocked(t.Context(), cfg.Stanza, "Sales", "{another}"))
	require.NoError(t, os.Remove(server.path))
	require.ErrorContains(t, run(t.Context()), "END BACKUP")
	assert.True(t, server.locked)
	assert.True(t, marked())
	assert.Len(t, stored(t, cfg), 4)
}

// Cancelled before it is locked.
func TestArchiveCancelledEarly(t *testing.T) {
	server := newArchiveServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	server.onState = cancel
	server.onLock = func() { t.Error("it must not lock the database") }
	cfg := archiveConfig(t)
	err := Backup(ctx, slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, server), "Sales", repo.Full)
	require.ErrorIs(t, err, context.Canceled)
}

func TestArchiveUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every file")
	}
	cfg := archiveConfig(t)
	server := newArchiveServer(t)
	server.onLock = func() { t.Error("it must not lock the database") }
	require.NoError(t, os.Chmod(server.path, 0))
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, server), "Sales", repo.Full)
	require.ErrorContains(t, err, "setfacl")
	assert.ErrorContains(t, err, filepath.Dir(server.path))
}

// headerFailure is a Source whose database files have a header that can't be
// read.
type headerFailure struct {
	Source
	err error
}

func (h headerFailure) OpenDatabase(ctx context.Context, database firebird.Database) (firebird.File, error) {
	file, err := h.Source.OpenDatabase(ctx, database)
	return unreadableHeader{file, h.err}, err
}

type unreadableHeader struct {
	firebird.File
	err error
}

func (u unreadableHeader) Header() (firebird.BackupHeader, error) {
	return firebird.BackupHeader{}, u.err
}

func TestArchiveHeaderError(t *testing.T) {
	cfg := archiveConfig(t)
	server := newArchiveServer(t)
	lost := errors.New("connection lost")
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, headerFailure{onThisHost(cfg, server), lost}, "Sales", repo.Full)
	require.ErrorIs(t, err, lost)
	// It may also be another file.
	require.ErrorContains(t, err, "data-local-path")
	assert.False(t, server.locked)
	_, marked, err := repo.New(cfg.RepoPath).Locked(t.Context(), cfg.Stanza, "Sales")
	require.NoError(t, err)
	assert.False(t, marked)
	assert.Empty(t, stored(t, cfg))
}

// disturbed is a Source that calls do when the file of a database has been
// copied.
type disturbed struct {
	Source
	do func()
}

func (d disturbed) OpenDatabase(ctx context.Context, database firebird.Database) (firebird.File, error) {
	file, err := d.Source.OpenDatabase(ctx, database)
	return disturbedFile{file, d.do}, err
}

type disturbedFile struct {
	firebird.File
	do func()
}

func (d disturbedFile) Read(p []byte) (int, error) {
	n, err := d.File.Read(p)
	if errors.Is(err, io.EOF) {
		d.do()
	}
	return n, err
}

func TestArchiveLostLock(t *testing.T) {
	tests := []struct {
		name    string
		disturb func(t *testing.T, s *archiveServer, cancel func())
		locked  bool // at the end, by someone else
		want    string
	}{
		{"unlocked", func(t *testing.T, s *archiveServer, _ func()) {
			page := checkPage(guid1)
			page[43] = 0 // the state of the backup
			require.NoError(t, os.WriteFile(s.path, page, 0o600))
			s.locked = false
			s.unlockErr = errors.New("not locked")
		}, false, "not by FBVault"},
		{"locked again", func(t *testing.T, s *archiveServer, _ func()) { s.write(t, guid2) }, true, "not by FBVault"},
		{"locked again and cancelled", func(t *testing.T, s *archiveServer, cancel func()) {
			s.write(t, guid2)
			cancel()
		}, true, "canceled"},
		{"unreadable", func(t *testing.T, s *archiveServer, _ func()) { require.NoError(t, os.Remove(s.path)) }, false, "can't tell"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := archiveConfig(t)
			server := newArchiveServer(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			source := disturbed{onThisHost(cfg, server), func() { tt.disturb(t, server, cancel) }}
			err := Backup(ctx, slog.New(slog.DiscardHandler), cfg, source, "Sales", repo.Full)
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), "may still be locked")
			assert.Empty(t, stored(t, cfg))
			assert.Equal(t, tt.locked, server.locked)
			_, marked, err := repo.New(cfg.RepoPath).Locked(t.Context(), cfg.Stanza, "Sales")
			require.NoError(t, err)
			assert.False(t, marked)
		})
	}
}

func TestLogical(t *testing.T) { withFakeTime(t, testLogical) }

func testLogical(t *testing.T) {
	cfg := backupConfig(t)
	cfg.Mode = repo.Logical
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{}), "Sales", repo.Full))
	backups := stored(t, cfg)
	require.Len(t, backups, 1)
	assert.Equal(t, repo.Logical, backups[0].Mode)
	assert.Equal(t, "database.fbk", backups[0].Name)
	left, err := os.ReadDir(cfg.SpoolLocalPath)
	require.NoError(t, err)
	assert.Empty(t, left)

	// It is not the full backup that a differential one needs.
	cfg.Mode = repo.Physical
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), "Sales", repo.Diff))
	assert.Equal(t, repo.Full, stored(t, cfg)[1].Type)
}
