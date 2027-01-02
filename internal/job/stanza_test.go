package job

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
	"fbvault/internal/local"
	"fbvault/internal/lock"
	"fbvault/internal/repo"
	"fbvault/internal/s3"
)

// onThisHost returns the Firebird side of a stanza with a fake server and the
// real spool folder.
func onThisHost(cfg *config.Config, server local.Server) Firebird {
	return local.New(slog.New(slog.DiscardHandler), cfg, server)
}

func checkPage(token string) []byte { return firebird.SmallestBackup(token) }

// fakeServer has the spool folder at the same path as the tests.
type fakeServer struct {
	versionErr error
	restore    func(database, backup string) error
	backup     func(file string, level int) error
}

func (f fakeServer) Version(context.Context) (string, error) { return "test", f.versionErr }

func (f fakeServer) Restore(_ context.Context, database string, backups ...string) error {
	return f.restore(database, backups[0])
}

func (f fakeServer) Backup(_ context.Context, _, file string, level int) error {
	return f.backup(file, level)
}

func (fakeServer) Export(_ context.Context, _, file string) error {
	return os.WriteFile(file, []byte("exported"), 0o600)
}

func (fakeServer) Import(context.Context, string, string) error { return nil }

func (fakeServer) Database(context.Context, string) (firebird.Database, error) {
	return firebird.Database{}, nil
}

func (fakeServer) History(context.Context, string) ([]firebird.HistoryEntry, error) {
	return nil, nil
}

func (fakeServer) LockDatabase(context.Context, string) error { return nil }

func (fakeServer) UnlockDatabase(context.Context, string) error { return nil }

func copyBackup(database, backup string) error {
	data, err := os.ReadFile(backup)
	if err != nil {
		return err
	}
	return os.WriteFile(database, data, 0o600)
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	spool := t.TempDir()
	return &config.Config{Mode: repo.Physical, Stanza: "fb01", SpoolPath: spool, SpoolLocalPath: spool, RepoPath: t.TempDir()}
}

func TestCreateStanza(t *testing.T) {
	errServer := errors.New("server error")
	tests := []struct {
		name   string
		server fakeServer
		want   string // the error
	}{
		{"right", fakeServer{restore: copyBackup}, ""},
		{"no server", fakeServer{versionErr: errServer}, "server error"},
		{"server can't read", fakeServer{restore: func(string, string) error { return errServer }}, "server error"},
		{"server fails after writing", fakeServer{restore: func(database, backup string) error {
			return errors.Join(copyBackup(database, backup), errServer)
		}}, "server error"},
		{"file missing here", fakeServer{restore: func(string, string) error { return nil }}, "spool-local-path"},
		{"wrong file", fakeServer{restore: func(database, _ string) error {
			return os.WriteFile(database, []byte("other"), 0o600)
		}}, "wrong file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			folder := filepath.Join(cfg.RepoPath, "backup", "fb01")
			err := CreateStanza(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, tt.server))
			if tt.want == "" {
				require.NoError(t, err)
				assert.DirExists(t, folder)
			} else {
				require.ErrorContains(t, err, tt.want)
				assert.NoDirExists(t, folder)
			}
			left, err := os.ReadDir(cfg.SpoolLocalPath)
			require.NoError(t, err)
			assert.Empty(t, left)

			held, err := lock.Acquire(filepath.Join(cfg.RepoPath, "lock", "fb01.lock"))
			require.NoError(t, err, "the lock is released")
			assert.NoError(t, held.Release())
		})
	}
}

func TestCreateStanzaLocked(t *testing.T) {
	cfg := testConfig(t)
	cfg.LockPath = t.TempDir()
	held, err := lock.Acquire(filepath.Join(cfg.LockPath, "fb01.lock"))
	require.NoError(t, err)
	defer func() { assert.NoError(t, held.Release()) }()

	err = CreateStanza(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{restore: copyBackup}))
	assert.ErrorIs(t, err, lock.ErrLocked)
}

// The lock is in the repository, so it must not be what creates its folder: the
// error, of a parent that can't be read, shows that the parent is synced.
func TestCreateStanzaSyncsRepository(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read every folder")
	}
	parent := t.TempDir()
	cfg := testConfig(t)
	cfg.RepoPath = filepath.Join(parent, "repo")
	create := func() error {
		return CreateStanza(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{restore: copyBackup}))
	}
	require.NoError(t, os.Chmod(parent, 0o300))
	err := create()
	require.NoError(t, os.Chmod(parent, 0o700)) //nolint:gosec // a folder
	require.ErrorContains(t, err, "sync")
	require.NoError(t, create())
}

// serveWithoutConditions serves a bucket on an S3 server that ignores the
// conditions of the requests. keys returns those of its objects.
func serveWithoutConditions(t *testing.T) (settings *config.S3, keys func() []string) {
	t.Helper()
	var mu sync.Mutex // protects objects and writes
	objects, writes := make(map[string][]byte), 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			writes++
			objects[r.URL.Path] = data
			w.Header().Set("ETag", strconv.Itoa(writes))
		case http.MethodDelete:
			delete(objects, r.URL.Path)
		default:
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
			}
			_, _ = w.Write(data)
		}
	}))
	t.Cleanup(server.Close)
	return &config.S3{Endpoint: server.URL, Region: "r", Bucket: "b", URIStyle: s3.PathStyle, Key: "k", KeySecret: "s", VerifyTLS: true}, func() []string {
		mu.Lock()
		defer mu.Unlock()
		var all []string
		for key := range objects {
			all = append(all, key)
		}
		return all
	}
}

func TestCreateStanzaWithoutConditions(t *testing.T) {
	cfg := testConfig(t)
	cfg.RepoPath = "/"
	var keys func() []string
	cfg.S3, keys = serveWithoutConditions(t)
	create := func() error {
		return CreateStanza(t.Context(), slog.New(slog.DiscardHandler), cfg, onThisHost(cfg, fakeServer{restore: copyBackup}))
	}
	err := create()
	require.ErrorIs(t, err, repo.ErrNoConditions)
	require.ErrorContains(t, err, "lock-path")
	assert.Empty(t, keys(), "no stanza")

	cfg.LockPath = t.TempDir()
	require.NoError(t, create(), "the lock is not in the bucket")
	assert.Equal(t, []string{"/b/backup/fb01/.folder"}, keys())
}
