package job

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/firebird"
	"fbvault/internal/repo"
)

type historyServer struct {
	history []firebird.HistoryEntry
	err     error
}

func (s historyServer) History(context.Context, string) ([]firebird.HistoryEntry, error) {
	return s.history, s.err
}

func TestListAndHistory(t *testing.T) {
	cfg := testConfig(t)
	_, err := List(t.Context(), slog.New(slog.DiscardHandler), cfg, "")
	require.ErrorContains(t, err, "stanza-create")
	require.NoError(t, repo.New(cfg.RepoPath).CreateStanza(t.Context(), "fb01"))
	backups, err := List(t.Context(), slog.New(slog.DiscardHandler), cfg, "")
	require.NoError(t, err)
	assert.Empty(t, backups)

	cfg.CompressType = "none"
	logger := slog.New(slog.DiscardHandler)
	// The folder of the path, %2F..., sorts before the alias as its name does.
	for _, database := range []string{"Sales", "/data/a.fdb"} {
		require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), database, repo.Full))
	}
	backups, err = List(t.Context(), slog.New(slog.DiscardHandler), cfg, "")
	require.NoError(t, err)
	require.Len(t, backups, 2)
	assert.Equal(t, "/data/a.fdb", backups[0].Database)
	backups, err = List(t.Context(), slog.New(slog.DiscardHandler), cfg, "Sales")
	require.NoError(t, err)
	require.Len(t, backups, 1)

	server := historyServer{history: []firebird.HistoryEntry{{Number: 1, GUID: "{other}"}, {Number: 2, GUID: backups[0].GUID}}}
	history, err := History(t.Context(), slog.New(slog.DiscardHandler), cfg, server, "Sales")
	require.NoError(t, err)
	require.Len(t, history, 2)
	assert.Nil(t, history[0].Backup)
	require.NotNil(t, history[1].Backup)
	assert.Equal(t, backups[0].ID, *history[1].Backup)

	_, err = History(t.Context(), slog.New(slog.DiscardHandler), cfg, historyServer{err: errors.New("no connection")}, "Sales")
	assert.ErrorContains(t, err, "no connection")
}
