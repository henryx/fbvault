package config

import (
	"bytes"
	"log/slog"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const withS3 = `[stanza.fb01.repo]
type = "s3"
s3-bucket = "backups"
s3-region = "eu-south-1"
s3-key = "THE-KEY"
s3-key-secret = "THE-SECRET"
`

func loadRepo(t *testing.T, content string, flags map[string]string) (*Config, error) {
	t.Helper()
	all := map[string]string{"stanza": "fb01"}
	maps.Copy(all, flags)
	return Load(t.Context(), Sources{File: write(t, content), Flags: all, LookupEnv: noEnv}, UsesRepository)
}

func TestLoadS3(t *testing.T) {
	c, err := loadRepo(t, withS3, nil)
	require.NoError(t, err)
	assert.Equal(t, "s3", c.RepoType)
	assert.Equal(t, "/", c.RepoPath)
	assert.Equal(t, &S3{Bucket: "backups", Region: "eu-south-1", URIStyle: "host", Key: "THE-KEY", KeySecret: "THE-SECRET", VerifyTLS: true}, c.S3)

	c, err = loadRepo(t, withS3+`path = "/fbvault"
s3-endpoint = "https://minio.example.com:9000"
s3-uri-style = "path"
s3-ca-file = "/etc/ca.crt"
s3-verify-tls = false
`, map[string]string{"repo-s3-bucket": "others"})
	require.NoError(t, err)
	assert.Equal(t, "/fbvault", c.RepoPath)
	assert.Equal(t, &S3{Bucket: "others", Endpoint: "https://minio.example.com:9000", Region: "eu-south-1", URIStyle: "path",
		Key: "THE-KEY", KeySecret: "THE-SECRET", CAFile: "/etc/ca.crt"}, c.S3)

	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("settings", "settings", c)
	assert.Contains(t, logs.String(), "repo-s3-bucket=others")
	assert.Contains(t, logs.String(), "repo-s3-verify-tls=false")
	assert.NotContains(t, logs.String(), "THE-SECRET")
	assert.NotContains(t, logs.String(), "THE-KEY")

	c, err = loadRepo(t, "", nil)
	require.NoError(t, err)
	assert.Nil(t, c.S3)
}

func TestLoadS3Errors(t *testing.T) {
	tests := []struct {
		name, content string
		flags         map[string]string
		want          string
		missing       bool
	}{
		{"missing settings", "[stanza.fb01.repo]\ntype = \"s3\"\n", nil, "repo-s3-bucket, repo-s3-region, repo-s3-key, repo-s3-key-secret", true},
		{"local with s3", "[stanza.fb01.repo]\ns3-bucket = \"backups\"\n", nil, "repo-s3-bucket in the configuration file: it needs repo-type s3", false},
		{"local with a flag", "", map[string]string{"repo-s3-verify-tls": "false"}, "--repo-s3-verify-tls: it needs repo-type s3", false},
		{"local replaces s3", withS3, map[string]string{"repo-type": "local"}, "it needs repo-type s3", false},
		{"endpoint", withS3, map[string]string{"repo-s3-endpoint": "minio:9000"}, "--repo-s3-endpoint: must be https://", false},
		{"bucket", withS3, map[string]string{"repo-s3-bucket": "a/b"}, "--repo-s3-bucket", false},
		{"region", withS3, map[string]string{"repo-s3-region": "a b"}, "--repo-s3-region", false},
		{"style", withS3 + "s3-uri-style = \"virtual\"\n", nil, "s3-uri-style: must be one of host, path", false},
		{"verify-tls", withS3 + "s3-verify-tls = \"no\"\n", nil, "s3-verify-tls: must be true or false, without quotes", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadRepo(t, tt.content, tt.flags)
			require.ErrorContains(t, err, tt.want)
			if tt.missing {
				require.ErrorIs(t, err, ErrMissing)
			}
			assert.NotContains(t, err.Error(), "THE-SECRET")
		})
	}
}
