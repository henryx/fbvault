package job

import (
	"encoding/xml"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/s3"
)

// serveRepository serves a local repository as the bucket "b" of an S3 server
// that only reads, and returns the settings to use it. data answers the
// requests of the data of the backups. While down is true, the server refuses the
// others.
func serveRepository(t *testing.T, cfg *config.Config, down *atomic.Bool, data http.HandlerFunc) *config.Config {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(cfg.RepoPath, "backup", cfg.Stanza, ".folder"), nil, 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/database.") {
			data(w, r)
			return
		}
		if down.Load() {
			refuse(w)
			return
		}
		if !r.URL.Query().Has("list-type") {
			http.ServeFile(w, r, servedFile(cfg, r))
			return
		}
		type prefix struct{ Prefix string }
		answer := struct {
			XMLName        xml.Name `xml:"ListBucketResult"`
			CommonPrefixes []prefix
		}{}
		folder := r.URL.Query().Get("prefix")
		entries, _ := os.ReadDir(filepath.Join(cfg.RepoPath, folder)) // no objects if it is missing
		for _, entry := range entries {
			if entry.IsDir() {
				answer.CommonPrefixes = append(answer.CommonPrefixes, prefix{folder + entry.Name() + "/"})
			}
		}
		assert.NoError(t, xml.NewEncoder(w).Encode(answer))
	}))
	t.Cleanup(server.Close)
	inBucket := *cfg
	inBucket.RepoPath = "/"
	inBucket.S3 = &config.S3{Endpoint: server.URL, Region: "r", Bucket: "b", URIStyle: s3.PathStyle, Key: "k", KeySecret: "s", VerifyTLS: true}
	return &inBucket
}

// servedFile returns the file that a request is for.
func servedFile(cfg *config.Config, r *http.Request) string {
	return filepath.Join(cfg.RepoPath, strings.TrimPrefix(r.URL.Path, "/b/"))
}

// cutData sends a part of the data, and closes the connection.
func cutData(w http.ResponseWriter) {
	w.Header().Set("Content-Length", "1000")
	_, _ = w.Write([]byte("da"))
	_ = http.NewResponseController(w).Flush()
	panic(http.ErrAbortHandler)
}

// refuse answers as for an archived object.
func refuse(w http.ResponseWriter) {
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte("<Error><Code>InvalidObjectState</Code></Error>"))
}

func TestVerifyOnS3(t *testing.T) {
	type answers map[int]func(w http.ResponseWriter, r *http.Request, folder string) // by backup
	lost := func(w http.ResponseWriter, _ *http.Request, _ string) { cutData(w) }
	changed := func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = w.Write([]byte("other")) }
	tests := []struct {
		name string
		data answers // for the data of some of the four backups
		down bool    // whether the server refuses everything after one of them
		want []string
		what string // in the message of the second one
	}{
		{"good", nil, false, []string{"ok", "ok", "ok", "ok"}, ""},
		{"connection lost", answers{1: lost}, false, []string{"ok", "unreadable", "unreadable", "unreadable"}, "unexpected EOF"},
		{"refused", answers{1: func(w http.ResponseWriter, _ *http.Request, _ string) { refuse(w) }}, false,
			[]string{"ok", "unreadable", "unreadable", "unreadable"}, "InvalidObjectState"},
		{"missing", answers{1: func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusNotFound) }}, false,
			[]string{"ok", "damaged", "unusable", "unusable"}, "is missing"},
		{"changed", answers{1: changed}, false, []string{"ok", "damaged", "unusable", "unusable"}, "checksum"},
		{"damaged before an unreadable one", answers{1: changed, 2: lost}, false, []string{"ok", "damaged", "unreadable", "unusable"}, "checksum"},
		{"damaged after an unreadable one", answers{1: lost, 2: changed}, false, []string{"ok", "unreadable", "damaged", "unusable"}, "EOF"},
		{"no answer any more", answers{1: lost}, true, []string{"ok", "unreadable", "unreadable", "unreadable"}, "EOF"},
		{"deleted meanwhile", answers{1: func(w http.ResponseWriter, _ *http.Request, folder string) {
			if err := os.RemoveAll(folder); err != nil {
				t.Error(err)
			}
			cutData(w)
		}}, false, []string{"ok"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := backupConfig(t)
			folders := addChain(t, cfg)
			var down atomic.Bool
			var late atomic.Int32 // the requests of data while it is down
			inBucket := serveRepository(t, cfg, &down, func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					late.Add(1)
				}
				file := servedFile(cfg, r)
				i := slices.Index(folders, filepath.Dir(file))
				if answer := tt.data[i]; answer != nil {
					down.Store(tt.down)
					answer(w, r, folders[i])
					return
				}
				http.ServeFile(w, r, file)
			})
			got, err := Verify(t.Context(), slog.New(slog.DiscardHandler), inBucket, "", "")
			require.NoError(t, err)
			results := []string{}
			for _, v := range got {
				results = append(results, v.Result)
				assert.Equal(t, v.Result == "ok", v.Message == "")
			}
			assert.Equal(t, tt.want, results)
			if len(got) > 1 {
				assert.Contains(t, got[1].Message, tt.what)
			}
			assert.Zero(t, late.Load(), "it tried the others")
		})
	}
}
