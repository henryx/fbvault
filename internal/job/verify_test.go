package job

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/repo"
)

// addChain adds a full backup and three incremental ones, each based on the one
// before it, and returns the folder of each.
func addChain(t *testing.T, cfg *config.Config) []string {
	t.Helper()
	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	full := repo.NewID(repo.Physical, repo.Full, start, "")
	var folders []string
	basedOn := ""
	for i := range 4 {
		b := repo.Backup{ID: full, Mode: repo.Physical, Type: repo.Full, Database: "Sales", BasedOn: basedOn, Start: start.Add(time.Duration(i) * time.Hour)}
		if i > 0 {
			b.Type = repo.Incr
			b.ID = repo.NewID(repo.Physical, repo.Incr, b.Start, full)
		}
		_, err := repo.New(cfg.RepoPath).Add(t.Context(), cfg.Stanza, b, "zst", strings.NewReader("data"))
		require.NoError(t, err)
		basedOn = b.ID
		folders = append(folders, filepath.Join(cfg.RepoPath, "backup", "fb01", "Sales", b.ID))
	}
	return folders
}

func TestVerify(t *testing.T) {
	const data = "database.nbk.zst"
	tests := []struct {
		name   string
		damage func(t *testing.T, folders []string)
		set    int // the backup to verify; -1: all
		want   []string
		what   string // in the message of the second one
	}{
		{"nothing", func(*testing.T, []string) {}, -1, []string{"ok", "ok", "ok", "ok"}, ""},
		{"data", func(t *testing.T, f []string) {
			require.NoError(t, os.WriteFile(filepath.Join(f[1], data), []byte("other"), 0o600))
		}, -1, []string{"ok", "damaged", "unusable", "unusable"}, "checksum"},
		{"no data", func(t *testing.T, f []string) { require.NoError(t, os.Remove(filepath.Join(f[1], data))) },
			-1, []string{"ok", "damaged", "unusable", "unusable"}, data + " is missing"},
		{"description", func(t *testing.T, f []string) {
			require.NoError(t, os.Truncate(filepath.Join(f[1], "backup.json"), 0))
		}, -1, []string{"ok", "damaged", "unusable", "unusable"}, "backup.json"},
		{"description, of a chosen one", func(t *testing.T, f []string) {
			require.NoError(t, os.Truncate(filepath.Join(f[1], "backup.json"), 0))
		}, 2, []string{"damaged", "unusable"}, "it needs"},
		{"no base", func(t *testing.T, f []string) { require.NoError(t, os.RemoveAll(f[0])) },
			-1, []string{"unusable", "unusable", "unusable"}, "not in the repository"},
		{"after a chosen one", func(t *testing.T, f []string) { require.NoError(t, os.Remove(filepath.Join(f[3], data))) },
			2, []string{"ok", "ok", "ok"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := backupConfig(t)
			folders := addChain(t, cfg)
			tt.damage(t, folders)
			database, id := "", ""
			if tt.set >= 0 {
				database, id = "Sales", filepath.Base(folders[tt.set])
			}
			got, err := Verify(t.Context(), slog.New(slog.DiscardHandler), cfg, database, id)
			require.NoError(t, err)
			results := []string{}
			for _, v := range got {
				results = append(results, v.Result)
				assert.Equal(t, v.Result == "ok", v.Message == "")
			}
			assert.Equal(t, tt.want, results)
			assert.Contains(t, got[1].Message, tt.what)
		})
	}
}

// onLog calls a function at each record.
type onLog struct {
	slog.Handler
	do func()
}

func (h onLog) Handle(context.Context, slog.Record) error { h.do(); return nil }
func (onLog) Enabled(context.Context, slog.Level) bool    { return true }

func TestVerifyDeletedMeanwhile(t *testing.T) {
	cfg := backupConfig(t)
	full1, _, full2 := addBackups(t, cfg, "Sales")
	quiet := slog.New(slog.DiscardHandler)
	deleted := false
	logger := slog.New(onLog{slog.DiscardHandler, func() {
		if !deleted {
			deleted = true
			assert.NoError(t, Delete(t.Context(), quiet, cfg, "Sales", full1, true))
		}
	}})
	got, err := Verify(t.Context(), logger, cfg, "", "")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, []string{full2, "ok"}, []string{got[0].ID, got[0].Result})
}

func TestVerifyFails(t *testing.T) {
	cfg := testConfig(t)
	logger := slog.New(slog.DiscardHandler)
	_, err := Verify(t.Context(), logger, cfg, "", "")
	require.ErrorContains(t, err, "stanza-create")

	cfg = backupConfig(t)
	folders := addChain(t, cfg)
	_, err = Verify(t.Context(), logger, cfg, "Sales", "nosuch")
	require.ErrorContains(t, err, "nosuch")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Verify(ctx, logger, cfg, "", "")
	require.ErrorIs(t, err, context.Canceled)
	if os.Getuid() != 0 {
		// It says nothing of the backup.
		require.NoError(t, os.Chmod(filepath.Join(folders[3], "database.nbk.zst"), 0))
		got, err := Verify(t.Context(), logger, cfg, "", "")
		require.NoError(t, err)
		require.Len(t, got, 4)
		assert.Equal(t, "ok", got[2].Result)
		assert.Equal(t, "unreadable", got[3].Result)
		assert.Contains(t, got[3].Message, "permission denied")
	}
}
