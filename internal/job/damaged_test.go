package job

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/repo"
)

func TestDeleteWithDamaged(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	full1, diff1, full2 := addBackups(t, cfg, "Sales")
	folder := filepath.Join(cfg.RepoPath, "backup", "fb01", "Sales")
	require.NoError(t, os.Truncate(filepath.Join(folder, full1, "backup.json"), 0))

	require.ErrorContains(t, Delete(t.Context(), logger, cfg, "Sales", full2, true), full1)
	require.ErrorContains(t, Delete(t.Context(), logger, cfg, "Sales", "nosuch", true), "nosuch")
	require.ErrorContains(t, Delete(t.Context(), logger, cfg, "Sales", full1, false), diff1, "it needs the damaged one")
	assert.DirExists(t, filepath.Join(folder, full1))
	require.NoError(t, Delete(t.Context(), logger, cfg, "Sales", full1, true))
	assert.Equal(t, []string{full2}, listed(t, cfg, "Sales"))
}

func TestBackupWithDamaged(t *testing.T) { withFakeTime(t, testBackupWithDamaged) }

func testBackupWithDamaged(t *testing.T) {
	cfg := backupConfig(t)
	full1, _, full2 := addBackups(t, cfg, "Sales")
	require.NoError(t, os.Truncate(filepath.Join(cfg.RepoPath, "backup", "fb01", "Sales", full2, "backup.json"), 0))
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	server := fakeServer{backup: fakeBackup(guid1)}

	require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", repo.Full))
	assert.Contains(t, logs.String(), full2)
	cfg.ExpireAuto, cfg.RetentionFull = true, 1
	err := Backup(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", repo.Full)
	require.ErrorContains(t, err, "is stored")
	require.ErrorContains(t, err, full2)
	assert.Contains(t, listed(t, cfg, "Sales"), full1, "nothing expires")
}
