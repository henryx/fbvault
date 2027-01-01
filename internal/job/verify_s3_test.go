package job

import (
	"encoding/xml"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/repo"
	"fbvault/internal/s3"
)

// serveRepository serves a local repository as the bucket "b" of an S3 server
// that only reads, and returns the settings to use it. data answers the
// requests of the data of the backups.
func serveRepository(t *testing.T, cfg *config.Config, data http.HandlerFunc) *config.Config {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(cfg.RepoPath, "backup", cfg.Stanza, ".folder"), nil, 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/database.") {
			data(w, r)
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
func cutData(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = w.Write([]byte("da"))
	_ = http.NewResponseController(w).Flush()
	panic(http.ErrAbortHandler)
}

func TestVerifyOnS3(t *testing.T) {
	tests := []struct {
		name string
		// data answers for the second backup of four; nil: as for the others.
		data func(w http.ResponseWriter, r *http.Request, folder string)
		want []string // nil: an error
		what string   // in the error
	}{
		{"good", nil, []string{"ok", "ok", "ok", "ok"}, ""},
		{"connection lost", func(w http.ResponseWriter, r *http.Request, _ string) { cutData(w, r) }, nil, "unexpected EOF"},
		{"refused", func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<Error><Code>InvalidObjectState</Code></Error>"))
		}, nil, "InvalidObjectState"},
		{"missing", func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusNotFound) },
			[]string{"ok", "damaged", "unusable", "unusable"}, ""},
		{"changed", func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = w.Write([]byte("other")) },
			[]string{"ok", "damaged", "unusable", "unusable"}, ""},
		{"deleted meanwhile", func(w http.ResponseWriter, r *http.Request, folder string) {
			if err := os.RemoveAll(folder); err != nil {
				t.Error(err)
			}
			cutData(w, r)
		}, []string{"ok"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := backupConfig(t)
			folders := addChain(t, cfg)
			id := filepath.Base(folders[1])
			inBucket := serveRepository(t, cfg, func(w http.ResponseWriter, r *http.Request) {
				if file := servedFile(cfg, r); tt.data == nil || filepath.Dir(file) != folders[1] {
					http.ServeFile(w, r, file)
					return
				}
				tt.data(w, r, folders[1])
			})
			got, err := Verify(t.Context(), slog.New(slog.DiscardHandler), inBucket, "", "")
			if tt.want == nil {
				require.ErrorIs(t, err, repo.ErrUnreadable)
				require.ErrorContains(t, err, id)
				require.ErrorContains(t, err, tt.what)
				return
			}
			require.NoError(t, err)
			results := []string{}
			for _, v := range got {
				results = append(results, v.Result)
			}
			assert.Equal(t, tt.want, results)
		})
	}
}
