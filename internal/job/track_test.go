package job

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/repo"
)

// slowServer works until its context is done.
type slowServer struct {
	fakeServer
	started chan struct{}
}

func (s slowServer) Backup(ctx context.Context, _, file string, _ int) error {
	if err := os.WriteFile(file, []byte("part"), 0o600); err != nil {
		return err
	}
	close(s.started)
	<-ctx.Done()
	return ctx.Err()
}

func lastJob(t *testing.T, cfg *config.Config) repo.Job {
	t.Helper()
	jobs, err := Status(t.Context(), slog.New(slog.DiscardHandler), cfg)
	require.NoError(t, err)
	require.NotEmpty(t, jobs)
	return jobs[0]
}

func TestCancel(t *testing.T) { withFakeTime(t, testCancel) }

func testCancel(t *testing.T) {
	cfg := backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	require.ErrorContains(t, Cancel(t.Context(), logger, cfg), "running")

	server := slowServer{started: make(chan struct{})}
	result := make(chan error, 1)
	// It ends when Cancel cancels the backup.
	go func() { result <- Backup(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", repo.Full) }()
	<-server.started
	j := lastJob(t, cfg)
	assert.Equal(t, repo.Running, j.State)
	assert.Equal(t, "the server is making the backup", j.Message)

	require.NoError(t, Cancel(t.Context(), logger, cfg))
	// The job has left the spool folder clean when Cancel returns.
	left, err := os.ReadDir(cfg.SpoolLocalPath)
	require.NoError(t, err)
	assert.Empty(t, left)
	require.ErrorIs(t, <-result, context.Canceled)
	j = lastJob(t, cfg)
	assert.Equal(t, repo.Cancelled, j.State)
	assert.Equal(t, "the server is making the backup", j.Message)
	assert.Empty(t, stored(t, cfg))
}

// requesterFunc is a cancelRequester.
type requesterFunc func(ctx context.Context) (bool, error)

func (f requesterFunc) CancelRequested(ctx context.Context) (bool, error) { return f(ctx) }

func TestWatchCancelErrors(t *testing.T) {
	tests := map[string]struct {
		request requesterFunc
		warns   bool
	}{
		"the job ends during a request": {func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}, false},
		"the server fails": {func(context.Context) (bool, error) {
			return false, errors.New("server down")
		}, true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var logged bytes.Buffer
				ended := make(chan struct{})
				// It ends when ctx does.
				go func() {
					defer close(ended)
					watchCancel(ctx, cancel, slog.New(slog.NewTextHandler(&logged, nil)), test.request)
				}()
				time.Sleep(cancelPoll + cancelPoll/2)
				require.NoError(t, ctx.Err(), "the job goes on")
				cancel()
				<-ended
				if test.warns {
					assert.Contains(t, logged.String(), "server down")
				} else {
					assert.Empty(t, logged.String())
				}
			})
		})
	}
}

func TestStatus(t *testing.T) {
	cfg := testConfig(t)
	_, err := Status(t.Context(), slog.New(slog.DiscardHandler), cfg)
	require.ErrorContains(t, err, "stanza-create")

	cfg = backupConfig(t)
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, Backup(t.Context(), logger, cfg, onThisHost(cfg, fakeServer{backup: fakeBackup(guid1)}), "Sales", repo.Full))
	id := stored(t, cfg)[0].ID
	j := lastJob(t, cfg)
	assert.Equal(t, repo.Completed, j.State)
	assert.Equal(t, id, j.Message)
	require.NotNil(t, j.Backup)
	assert.Equal(t, id, *j.Backup)

	server := &restoreServer{err: errors.New("file exists")}
	require.Error(t, Restore(t.Context(), logger, cfg, onThisHost(cfg, server), "Sales", "", ""))
	j = lastJob(t, cfg)
	assert.Equal(t, "restore", j.Command)
	assert.Equal(t, repo.Failed, j.State)
	assert.Contains(t, j.Message, "file exists")
	assert.Equal(t, id, *j.Backup)
}
