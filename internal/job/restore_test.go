package job

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/lock"
	"fbvault/internal/repo"
	"fbvault/internal/storage"
)

// restoreServer records what it is asked to restore.
type restoreServer struct {
	fakeServer
	err     error
	target  string
	content [][]byte
}

func (s *restoreServer) Restore(_ context.Context, target string, backups ...string) error {
	s.target = target
	s.content = nil
	for _, name := range backups {
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		s.content = append(s.content, data)
	}
	return s.err
}

func TestRestore(t *testing.T) { withFakeTime(t, testRestore) }

func testRestore(t *testing.T) {
	cfg := backupConfig(t)
	cfg.CompressType = "zst"
	logger := slog.New(slog.DiscardHandler)
	for _, backupType := range []string{repo.Full, repo.Diff} {
		require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), "Sales", backupType))
	}
	backups := stored(t, cfg)
	server := &restoreServer{}
	run := func(id, target string) error {
		err := Restore(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", id, target)
		left, readErr := os.ReadDir(cfg.SpoolLocalPath)
		require.NoError(t, readErr)
		assert.Empty(t, left, "the spool folder")
		return err
	}

	require.NoError(t, run("", ""))
	assert.Equal(t, "Sales", server.target)
	require.Len(t, server.content, 2)
	assert.Equal(t, checkPage(guid1), server.content[0])
	assert.True(t, bytes.HasPrefix(server.content[1], []byte("NBAK")))

	require.NoError(t, run(backups[0].ID, "/data/new.fdb"))
	assert.Equal(t, "/data/new.fdb", server.target)
	assert.Len(t, server.content, 1)

	server.err = errors.New("file exists")
	require.ErrorContains(t, run("", ""), "file exists")

	require.ErrorContains(t, run("nosuch", ""), "nosuch")
	var out bytes.Buffer
	held, err := lock.Acquire(filepath.Join(cfg.RepoPath, "lock", "fb01.lock"))
	require.NoError(t, err)
	require.ErrorIs(t, run("", ""), lock.ErrLocked)
	require.NoError(t, ListFiles(t.Context(), cfg, &out, "Sales", ""), "it takes no lock")
	require.NoError(t, held.Release())
	r := repo.New(cfg.RepoPath)
	assert.Equal(t, r.DataPath("fb01", backups[0])+"\n"+r.DataPath("fb01", backups[1])+"\n", out.String())

	// A damaged backup never reaches the server.
	server.content, server.target = nil, ""
	require.NoError(t, os.WriteFile(r.DataPath("fb01", backups[1]), []byte("damaged"), 0o600))
	require.ErrorIs(t, run("", ""), storage.ErrChecksum)
	assert.Empty(t, server.target)
}

func TestRestoreWithoutRoom(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), "Sales", repo.Full))
	b := stored(t, cfg)[0]
	file := filepath.Join(cfg.RepoPath, "backup", "fb01", "Sales", b.ID, "backup.json")
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	size := []byte(`"size": ` + strconv.FormatInt(b.Size, 10))
	require.Contains(t, string(data), string(size))
	require.NoError(t, os.WriteFile(file, bytes.Replace(data, size, []byte(`"size": 1152921504606846976`), 1), 0o600))
	// It must not be read.
	require.NoError(t, os.Remove(repo.New(cfg.RepoPath).DataPath("fb01", b)))

	server := &restoreServer{}
	err = Restore(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", "", "")
	require.ErrorContains(t, err, "needs 1.0 EiB in the spool folder")
	assert.Empty(t, server.target)
	assert.Equal(t, repo.Failed, lastJob(t, cfg).State)
}

func TestCheckRoom(t *testing.T) {
	chain := []repo.Backup{{File: storage.File{Size: 3 << 20}}, {File: storage.File{Size: 1 << 20}}}
	failed := errors.New("failed")
	for _, tt := range []struct {
		name string
		room room
		want string // the error; empty: none
	}{
		{"enough", room{free: 4 << 20, known: true}, ""},
		{"not enough", room{free: 4<<20 - 1, known: true}, "needs 4.0 MiB in the spool folder"},
		{"none", room{known: true}, "only 0 B"},
		{"unknown", room{}, ""},
		{"error", room{err: failed}, "failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkRoom(t.Context(), tt.room, chain)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

type room struct {
	free  int64
	known bool
	err   error
}

func (r room) FreeSpace(context.Context) (int64, bool, error) { return r.free, r.known, r.err }

// FBVault 0.1.0 stored them.
func TestRestoreIncomplete(t *testing.T) {
	cfg := backupConfig(t)
	data := checkPage(guid1)
	copy(data[150:], "\x02\x04/b.f") // the entry after the GUID: the second file
	b := repo.Backup{ID: "20261217-150000F", Type: repo.Full, Database: "Sales"}
	_, err := repo.New(cfg.RepoPath).Add(t.Context(), cfg.Stanza, b, "none", bytes.NewReader(data))
	require.NoError(t, err)
	server := &restoreServer{}
	err = Restore(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, server), "Sales", "", "")
	require.ErrorIs(t, err, errMoreFiles)
	require.ErrorContains(t, err, b.ID)
	assert.Empty(t, server.target, "it must not reach the server")
	left, err := os.ReadDir(cfg.SpoolLocalPath)
	require.NoError(t, err)
	assert.Empty(t, left)

	server.backup = func(file string, _ int) error { return os.WriteFile(file, data, 0o600) }
	err = Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, server), "Sales", repo.Full)
	require.ErrorIs(t, err, errMoreFiles)
	assert.Len(t, stored(t, cfg), 1)
}

func TestRestoreWithoutBackup(t *testing.T) {
	cfg := testConfig(t)
	logger := slog.New(slog.DiscardHandler)
	require.ErrorContains(t, Restore(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{}), "Sales", "", ""), "stanza-create")
	require.NoError(t, repo.New(cfg.RepoPath).CreateStanza(t.Context(), "fb01"))
	require.ErrorContains(t, Restore(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{}), "Sales", "", ""), "no backup of Sales")
	assert.ErrorContains(t, ListFiles(t.Context(), cfg, &bytes.Buffer{}, "Sales", ""), "no backup of Sales")
}
