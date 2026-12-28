package job

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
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

// fakeBackup writes a backup file as nbackup does: a level 0 one has guid, a
// level 1 one is based on it.
func fakeBackup(guid string) func(string, int) error {
	return func(file string, level int) error {
		data := checkPage(guid)
		if level == 1 {
			based := bytes.Clone(data[134:150])
			data = make([]byte, 4096)
			copy(data, "NBAK")
			binary.LittleEndian.PutUint16(data[4:], 2)
			binary.LittleEndian.PutUint16(data[6:], 1)
			copy(data[24:], based)
		}
		return os.WriteFile(file, data, 0o600)
	}
}

const guid1, guid2 = "0123456789abcdef", "fedcba9876543210"

func backupConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.CompressType = "none"
	require.NoError(t, repo.New(cfg.RepoPath).CreateStanza(cfg.Stanza))
	return cfg
}

func stored(t *testing.T, cfg *config.Config) []repo.Backup {
	t.Helper()
	backups, err := repo.New(cfg.RepoPath).Backups(cfg.Stanza, "Sales")
	require.NoError(t, err)
	return backups
}

func TestBackup(t *testing.T) {
	cfg := backupConfig(t)
	var logs bytes.Buffer
	run := func(backupType string, backup func(string, int) error) error {
		logs.Reset()
		err := Backup(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), cfg, fakeServer{backup: backup}, "Sales", backupType)
		left, readErr := os.ReadDir(cfg.SpoolLocalPath)
		require.NoError(t, readErr)
		assert.Empty(t, left, "the spool folder")
		return err
	}

	require.NoError(t, run(repo.Diff, fakeBackup(guid1)))
	assert.Contains(t, logs.String(), "level=WARN")
	require.NoError(t, run(repo.Full, fakeBackup(guid2)))
	assert.NotContains(t, logs.String(), "level=WARN")
	// Both start within a second: the ID needs different ones.
	require.NoError(t, run(repo.Diff, fakeBackup(guid1)))

	backups := stored(t, cfg)
	require.Len(t, backups, 3)
	assert.Equal(t, []string{repo.Full, repo.Full, repo.Diff}, []string{backups[0].Type, backups[1].Type, backups[2].Type})
	assert.Equal(t, backups[0].ID, backups[2].BasedOn, "found by GUID, not by time")

	require.ErrorContains(t, run(repo.Diff, fakeBackup("another backup..")), "--type full")
	require.ErrorContains(t, run(repo.Full, func(file string, _ int) error {
		return errors.Join(os.WriteFile(file, []byte("part"), 0o600), errors.New("disk full"))
	}), "disk full")
	require.ErrorContains(t, run(repo.Full, func(string, int) error { return nil }), "spool-local-path")
	require.ErrorContains(t, run(repo.Full, func(file string, _ int) error {
		return os.WriteFile(file, []byte("something else"), 0o600)
	}), "nbackup")
	assert.Len(t, stored(t, cfg), 3)
}

func TestBackupWithoutBase(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, Backup(t.Context(), logger, cfg, fakeServer{backup: fakeBackup(guid1)}, "Sales", repo.Full))
	err := Backup(t.Context(), logger, cfg, fakeServer{backup: func(string, int) error { return firebird.ErrNoBase }}, "Sales", repo.Diff)
	require.ErrorIs(t, err, firebird.ErrNoBase)
	require.ErrorContains(t, err, "--type full")
	assert.Len(t, stored(t, cfg), 1)
}

func TestBackupUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every file")
	}
	cfg := backupConfig(t)
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, fakeServer{backup: func(file string, _ int) error {
		return os.WriteFile(file, nil, 0)
	}}, "Sales", repo.Full)
	require.ErrorIs(t, err, fs.ErrPermission)
	require.ErrorContains(t, err, "setfacl")
	require.ErrorContains(t, err, cfg.SpoolLocalPath)
	assert.Empty(t, stored(t, cfg))
}

func TestBackupCleansSpool(t *testing.T) {
	cfg := backupConfig(t)
	left := filepath.Join(cfg.SpoolLocalPath, "fbvault-fb01-LEFT.nbk")
	others := []string{"fbvault-fb01-test-OTHER.nbk", "fbvault-fb02-OTHER.nbk", "file"}
	require.NoError(t, os.WriteFile(left, nil, 0o600))
	for _, name := range others {
		require.NoError(t, os.WriteFile(filepath.Join(cfg.SpoolLocalPath, name), nil, 0o600))
	}
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, fakeServer{backup: fakeBackup(guid1)}, "Sales", repo.Full))
	assert.NoFileExists(t, left)
	for _, name := range others {
		assert.FileExists(t, filepath.Join(cfg.SpoolLocalPath, name))
	}
}

func TestBackupWithoutStanza(t *testing.T) {
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), testConfig(t), fakeServer{}, "Sales", repo.Full)
	assert.ErrorContains(t, err, "stanza-create")
}

func TestBackupExpireAuto(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	_, _, full2 := addBackups(t, cfg, "Sales", "Other")
	cfg.ExpireAuto = true
	server := fakeServer{backup: fakeBackup(guid1)}
	require.ErrorIs(t, Backup(t.Context(), logger, cfg, server, "Sales", repo.Full), config.ErrMissing)
	assert.Len(t, listed(t, cfg, "Sales"), 3)

	cfg.RetentionFull = 2
	require.NoError(t, Backup(t.Context(), logger, cfg, server, "Sales", repo.Full))
	left := listed(t, cfg, "Sales")
	require.Len(t, left, 2)
	assert.Equal(t, full2, left[0])
	assert.Len(t, listed(t, cfg, "Other"), 3)
}
