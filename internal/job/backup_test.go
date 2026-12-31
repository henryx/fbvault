package job

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

// withFakeTime runs a test in which waiting takes no time: a backup waits for
// the next second if another one started in this one. The time starts after that
// of the backups that the tests add by themselves.
func withFakeTime(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)))
		test(t)
	})
}

func backupConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.CompressType = "none"
	require.NoError(t, repo.New(cfg.RepoPath).CreateStanza(t.Context(), cfg.Stanza))
	return cfg
}

func stored(t *testing.T, cfg *config.Config) []repo.Backup {
	t.Helper()
	backups, err := repo.New(cfg.RepoPath).Backups(t.Context(), cfg.Stanza, "Sales")
	require.NoError(t, err)
	return backups
}

func TestBackup(t *testing.T) { withFakeTime(t, testBackup) }

func testBackup(t *testing.T) {
	cfg := backupConfig(t)
	var logs bytes.Buffer
	run := func(backupType string, backup func(string, int) error) error {
		logs.Reset()
		err := Backup(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), cfg, onThisHost(cfg, fakeServer{backup: backup}), "Sales", backupType)
		left, readErr := os.ReadDir(cfg.SpoolLocalPath)
		require.NoError(t, readErr)
		assert.Empty(t, left, "the spool folder")
		return err
	}

	require.NoError(t, run(repo.Diff, fakeBackup(guid1)))
	assert.Contains(t, logs.String(), "level=WARN")
	require.NoError(t, run(repo.Full, fakeBackup(guid2)))
	assert.NotContains(t, logs.String(), "level=WARN")
	require.NoError(t, run(repo.Diff, fakeBackup(guid1)))

	backups := stored(t, cfg)
	require.Len(t, backups, 3)
	// Without the wait they would start in the same second, and so have the same ID.
	for i, b := range backups[1:] {
		assert.Equal(t, backups[i].Start.Add(time.Second), b.Start)
	}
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

func TestBackupIncremental(t *testing.T) { withFakeTime(t, testBackupIncremental) }

func testBackupIncremental(t *testing.T) {
	cfg := backupConfig(t)
	// The server bases each backup on the last one it made of the level below.
	guids := map[int]string{}
	var levels []int
	server := fakeServer{backup: func(file string, level int) error {
		levels = append(levels, level)
		own := fmt.Sprintf("backup %09d", len(levels))
		if level == 0 {
			guids[0] = own
			return os.WriteFile(file, checkPage(own), 0o600)
		}
		data := make([]byte, 4096)
		copy(data, "NBAK")
		binary.LittleEndian.PutUint16(data[4:], 2)
		binary.LittleEndian.PutUint16(data[6:], uint16(level)) //nolint:gosec // small
		copy(data[8:], own)
		copy(data[24:], guids[level-1])
		guids[level] = own
		return os.WriteFile(file, data, 0o600)
	}}
	run := func(backupType string) error {
		return Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, server), "Sales", backupType)
	}
	for _, backupType := range []string{repo.Incr, repo.Incr, repo.Incr, repo.Diff, repo.Incr} {
		require.NoError(t, run(backupType))
	}
	assert.Equal(t, []int{0, 1, 2, 1, 2}, levels)
	backups := stored(t, cfg)
	require.Len(t, backups, 5)
	assert.Equal(t, repo.Full, backups[0].Type)
	for i, base := range []int{0, 1, 0, 3} {
		assert.Equal(t, backups[base].ID, backups[i+1].BasedOn)
		assert.True(t, strings.HasPrefix(backups[i+1].ID, backups[0].ID+"_"))
	}

	// Another backup took the place of the last one.
	guids[2] = "made by hand...."
	require.ErrorContains(t, run(repo.Incr), "--type diff")
	guids[0] = "made by hand...."
	require.ErrorContains(t, run(repo.Diff), "--type full")
	assert.Len(t, stored(t, cfg), 5)
	require.NoError(t, run(repo.Full))
	guids[0] = "made by hand...."
	require.ErrorContains(t, run(repo.Incr), "--type full")
	assert.Len(t, stored(t, cfg), 6)
}

func TestBackupWithoutBase(t *testing.T) { withFakeTime(t, testBackupWithoutBase) }

func testBackupWithoutBase(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), "Sales", repo.Full))
	err := Backup(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{backup: func(string, int) error { return firebird.ErrNoBase }}), "Sales", repo.Diff)
	require.ErrorIs(t, err, firebird.ErrNoBase)
	require.ErrorContains(t, err, "--type full")
	assert.Len(t, stored(t, cfg), 1)
}

func TestBackupUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every file")
	}
	cfg := backupConfig(t)
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{backup: func(file string, _ int) error {
		return os.WriteFile(file, nil, 0)
	}}), "Sales", repo.Full)
	require.ErrorIs(t, err, fs.ErrPermission)
	require.ErrorContains(t, err, "setfacl")
	require.ErrorContains(t, err, cfg.SpoolLocalPath)
	assert.Empty(t, stored(t, cfg))
}

// closeSource is a Source whose backups call onClose when they are closed, which
// is after they are stored.
type closeSource struct {
	Source
	onClose func() error
}

type closeFile struct {
	firebird.File
	onClose func() error
}

func (s closeSource) Backup(ctx context.Context, database string, level int) (firebird.File, error) {
	file, err := s.Source.Backup(ctx, database, level)
	return closeFile{file, s.onClose}, err
}

func (f closeFile) Close() error { return errors.Join(f.File.Close(), f.onClose()) }

func TestBackupStoredThenError(t *testing.T) {
	cfg := backupConfig(t)
	busy := errors.New("spool folder busy")
	source := closeSource{onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), func() error { return busy }}
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, source, "Sales", repo.Full)
	require.ErrorIs(t, err, busy)
	backups := stored(t, cfg)
	require.Len(t, backups, 1)
	assert.ErrorContains(t, err, "the backup "+backups[0].ID+" is stored")
}

// The job succeeds, but its record can't be written.
func TestBackupWithoutRecord(t *testing.T) { withFakeTime(t, testBackupWithoutRecord) }

func testBackupWithoutRecord(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	cfg := backupConfig(t)
	cfg.RetentionFull, cfg.ExpireAuto = 1, true
	fb := onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)})
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, fb, "Sales", repo.Full))
	old := stored(t, cfg)[0].ID

	jobs := filepath.Join(cfg.RepoPath, "job", cfg.Stanza)
	t.Cleanup(func() { _ = os.Chmod(jobs, 0o700) })                          //nolint:gosec // a folder
	source := closeSource{fb, func() error { return os.Chmod(jobs, 0o500) }} //nolint:gosec // a folder
	var logs bytes.Buffer
	require.NoError(t, Backup(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), cfg, source, "Sales", repo.Full))
	assert.Contains(t, logs.String(), "level=WARN")
	backups := stored(t, cfg)
	require.Len(t, backups, 1)
	assert.NotEqual(t, old, backups[0].ID, "the old one expired")
}

func TestBackupCleansSpool(t *testing.T) {
	cfg := backupConfig(t)
	left := filepath.Join(cfg.SpoolLocalPath, "fbvault-fb01-LEFT.nbk")
	others := []string{"fbvault-fb01-test-OTHER.nbk", "fbvault-fb02-OTHER.nbk", "file"}
	require.NoError(t, os.WriteFile(left, nil, 0o600))
	for _, name := range others {
		require.NoError(t, os.WriteFile(filepath.Join(cfg.SpoolLocalPath, name), nil, 0o600))
	}
	require.NoError(t, Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), "Sales", repo.Full))
	assert.NoFileExists(t, left)
	for _, name := range others {
		assert.FileExists(t, filepath.Join(cfg.SpoolLocalPath, name))
	}
}

func TestBackupWithoutStanza(t *testing.T) {
	cfg := testConfig(t)
	err := Backup(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{}), "Sales", repo.Full)
	assert.ErrorContains(t, err, "stanza-create")
}

func TestBackupExpireAuto(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	_, _, full2 := addBackups(t, cfg, "Sales", "Other")
	cfg.ExpireAuto = true
	server := fakeServer{backup: fakeBackup(guid1)}
	require.ErrorIs(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", repo.Full), config.ErrMissing)
	assert.Len(t, listed(t, cfg, "Sales"), 3)

	cfg.RetentionFull = 2
	require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", repo.Full))
	left := listed(t, cfg, "Sales")
	require.Len(t, left, 2)
	assert.Equal(t, full2, left[0])
	assert.Len(t, listed(t, cfg, "Other"), 3)
}
