package job

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
)

// addBackups adds to the repository two full backups of each database, the
// first with a differential one, and returns their IDs.
func addBackups(t *testing.T, cfg *config.Config, databases ...string) (full1, diff1, full2 string) {
	t.Helper()
	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	full1 = repo.NewID(repo.Physical, repo.Full, start, "")
	diff1 = repo.NewID(repo.Physical, repo.Diff, start.Add(time.Hour), full1)
	full2 = repo.NewID(repo.Physical, repo.Full, start.Add(2*time.Hour), "")
	for _, database := range databases {
		for _, b := range []repo.Backup{
			{ID: full1, Type: repo.Full, Start: start},
			{ID: diff1, Type: repo.Diff, BasedOn: full1, Start: start.Add(time.Hour)},
			{ID: full2, Type: repo.Full, Start: start.Add(2 * time.Hour)},
		} {
			b.Database = database
			_, err := repo.New(cfg.RepoPath).Add(t.Context(), cfg.Stanza, b, "none", strings.NewReader("data"))
			require.NoError(t, err)
		}
	}
	return full1, diff1, full2
}

func listed(t *testing.T, cfg *config.Config, database string) []string {
	t.Helper()
	backups, err := List(t.Context(), slog.New(slog.DiscardHandler), cfg, database)
	require.NoError(t, err)
	result := []string{}
	for _, b := range backups {
		result = append(result, b.ID)
	}
	return result
}

func TestDelete(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	full1, diff1, full2 := addBackups(t, cfg, "Sales", "Other")

	err := Delete(t.Context(), logger, cfg, "Sales", full1, false)
	require.ErrorContains(t, err, diff1)
	require.ErrorContains(t, err, "--cascade")
	require.ErrorContains(t, Delete(t.Context(), logger, cfg, "Sales", "nosuch", true), "nosuch")
	held, err := lock.Acquire(filepath.Join(cfg.RepoPath, "lock", "fb01.lock"))
	require.NoError(t, err)
	require.ErrorIs(t, Delete(t.Context(), logger, cfg, "Sales", full2, false), lock.ErrLocked)
	require.NoError(t, held.Release())
	assert.Len(t, listed(t, cfg, "Sales"), 3)

	require.NoError(t, Delete(t.Context(), logger, cfg, "Sales", full1, true))
	assert.Equal(t, []string{full2}, listed(t, cfg, "Sales"))
	require.NoError(t, Delete(t.Context(), logger, cfg, "Sales", full2, false))
	assert.Empty(t, listed(t, cfg, "Sales"))
	assert.Len(t, listed(t, cfg, "Other"), 3)
}

func TestExpire(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	_, _, full2 := addBackups(t, cfg, "Sales", "Other")

	require.ErrorIs(t, Expire(t.Context(), logger, cfg, ""), config.ErrMissing)
	cfg.RetentionFull = 1
	expired, err := ListExpired(t.Context(), cfg, "")
	require.NoError(t, err)
	assert.Len(t, expired, 4)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, Expire(ctx, logger, cfg, ""), context.Canceled)
	assert.Len(t, listed(t, cfg, ""), 6)

	require.NoError(t, Expire(t.Context(), logger, cfg, "Sales"))
	assert.Equal(t, []string{full2}, listed(t, cfg, "Sales"))
	assert.Len(t, listed(t, cfg, "Other"), 3)
	require.NoError(t, Expire(t.Context(), logger, cfg, ""))
	assert.Equal(t, []string{full2, full2}, listed(t, cfg, ""))
}

// The differential backups go first, so an interruption leaves none alone.
func TestDeleteOrder(t *testing.T) {
	cfg := backupConfig(t)
	full1, diff1, _ := addBackups(t, cfg, "Sales")
	var logs strings.Builder
	require.NoError(t, Delete(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), cfg, "Sales", full1, true))
	assert.Less(t, strings.Index(logs.String(), "id="+diff1+"\n"), strings.Index(logs.String(), "id="+full1+"\n"))
}

// Each backup goes after those that need it, even if the clock went back.
func TestDeleteOrderOfChain(t *testing.T) {
	cfg := backupConfig(t)
	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	for _, b := range []repo.Backup{
		{ID: "F", Type: repo.Full, Start: start},
		{ID: "I1", Type: repo.Incr, BasedOn: "F", Start: start.Add(2 * time.Hour)},
		{ID: "I2", Type: repo.Incr, BasedOn: "I1", Start: start.Add(time.Hour)},
	} {
		b.Database = "Sales"
		_, err := repo.New(cfg.RepoPath).Add(t.Context(), cfg.Stanza, b, "none", strings.NewReader("data"))
		require.NoError(t, err)
	}
	var logs strings.Builder
	require.NoError(t, Delete(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), cfg, "Sales", "F", true))
	assert.Less(t, strings.Index(logs.String(), "id=I2"), strings.Index(logs.String(), "id=I1"))
	assert.Less(t, strings.Index(logs.String(), "id=I1"), strings.Index(logs.String(), "id=F"))
	assert.Empty(t, listed(t, cfg, "Sales"))
}
