package job

import (
	"bytes"
	"context"
	"errors"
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

func TestArchive(t *testing.T) {
	cfg := archiveConfig(t)
	server := newArchiveServer(t)
	var logs bytes.Buffer
	run := func(ctx context.Context) error {
		logs.Reset()
		return Backup(ctx, slog.New(slog.NewTextHandler(&logs, nil)), cfg, server, "Sales", repo.Full)
	}
	marked := func() bool {
		t.Helper()
		_, marked, err := repo.New(cfg.RepoPath).Locked(cfg.Stanza, "Sales")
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
	require.NoError(t, r.MarkLocked(cfg.Stanza, "Sales", "{another}"))
	server.locked = true
	require.ErrorContains(t, run(t.Context()), "not by FBVault")
	assert.True(t, server.locked)
	assert.False(t, marked())

	// Left locked, and the file can't be read.
	require.NoError(t, r.MarkLocked(cfg.Stanza, "Sales", "{another}"))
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
	err := Backup(ctx, slog.New(slog.DiscardHandler), archiveConfig(t), server, "Sales", repo.Full)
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
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, server, "Sales", repo.Full)
	require.ErrorContains(t, err, "setfacl")
	assert.ErrorContains(t, err, filepath.Dir(server.path))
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

func TestLogical(t *testing.T) {
	cfg := backupConfig(t)
	cfg.Mode = repo.Logical
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, fakeServer{}, "Sales", repo.Full))
	backups := stored(t, cfg)
	require.Len(t, backups, 1)
	assert.Equal(t, repo.Logical, backups[0].Mode)
	assert.Equal(t, "database.fbk", backups[0].Name)
	left, err := os.ReadDir(cfg.SpoolLocalPath)
	require.NoError(t, err)
	assert.Empty(t, left)

	// It is not the full backup that a differential one needs.
	cfg.Mode = repo.Physical
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, fakeServer{backup: fakeBackup(guid1)}, "Sales", repo.Diff))
	assert.Equal(t, repo.Full, stored(t, cfg)[1].Type)
}
