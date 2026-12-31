package job

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/lock"
	"fbvault/internal/repo"
)

func TestUnlockRefuses(t *testing.T) {
	host, err := os.Hostname()
	require.NoError(t, err)
	// It runs, but doesn't have the lock: its PID was of a command that ended.
	other := exec.CommandContext(t.Context(), "sleep", "60")
	require.NoError(t, other.Start())
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })

	for name, tt := range map[string]struct {
		owner lock.Owner
		want  string
	}{
		"another host":    {lock.Owner{Command: "backup", Host: "elsewhere", PID: other.Process.Pid}, "elsewhere"},
		"another process": {lock.Owner{Command: "backup", Host: host, PID: other.Process.Pid}, "container"},
		"unknown":         {lock.Owner{}, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := backupConfig(t)
			held, err := lock.Acquire(filepath.Join(cfg.RepoPath, "lock", "fb01.lock"))
			require.NoError(t, err)
			if tt.owner.PID != 0 {
				require.NoError(t, held.SetOwner(tt.owner))
			}
			for _, force := range []bool{false, true} {
				err := Unlock(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{}), force, 0)
				require.ErrorIs(t, err, lock.ErrLocked)
				if force {
					require.ErrorContains(t, err, tt.want)
				}
			}
			require.NoError(t, held.Release())
			require.NoError(t, Unlock(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{}), false, 0))
		})
	}
	assert.NoError(t, other.Process.Signal(syscall.Signal(0)), "it still runs")
}

func TestUnlockDatabases(t *testing.T) {
	cfg := archiveConfig(t)
	logger := slog.New(slog.DiscardHandler)
	server := newArchiveServer(t)
	server.unlockErr = errors.New("connection lost")
	for _, database := range []string{"Sales", "/data/a b.fdb"} {
		require.Error(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, server), database, repo.Full))
		server.locked = false
	}
	server.locked = true
	marked := func() []string {
		t.Helper()
		databases, err := repo.New(cfg.RepoPath).LockedDatabases(t.Context(), cfg.Stanza)
		require.NoError(t, err)
		return databases
	}
	assert.ElementsMatch(t, []string{"Sales", "/data/a b.fdb"}, marked())
	require.ErrorContains(t, Unlock(t.Context(), logger, cfg, onThisHost(cfg, server), false, 0), "connection lost")
	assert.Len(t, marked(), 2)

	server.unlockErr = nil
	require.NoError(t, Unlock(t.Context(), logger, cfg, onThisHost(cfg, server), false, 0))
	assert.Empty(t, marked())
	assert.False(t, server.locked)
}

func TestUnlockCancelled(t *testing.T) {
	cfg := backupConfig(t)
	path := filepath.Join(cfg.RepoPath, "lock", "fb01.lock")
	held, err := lock.Acquire(path)
	require.NoError(t, err)
	defer func() { assert.NoError(t, held.Release()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = waitForLock(ctx, slog.New(slog.DiscardHandler), cfg, repo.New(cfg.RepoPath), lock.Owner{}, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
