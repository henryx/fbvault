package config

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const withSFTP = `[stanza.fb01.repo]
type = "sftp"
path = "/srv/backup"
sftp-host = "backup.example.com"
sftp-user = "fbvault"
sftp-private-key-file = "/etc/fbvault/ssh/id"
sftp-known-hosts-file = "/etc/fbvault/ssh/known_hosts"
`

func TestLoadSFTP(t *testing.T) {
	c, err := loadRepo(t, withSFTP, nil)
	require.NoError(t, err)
	want := SFTP{Host: "backup.example.com", Port: 22, User: "fbvault", PrivateKeyFile: "/etc/fbvault/ssh/id", KnownHostsFile: "/etc/fbvault/ssh/known_hosts"}
	assert.Equal(t, &want, c.SFTP)
	assert.Equal(t, "/srv/backup", c.RepoPath)
	assert.Nil(t, c.S3)

	c, err = loadRepo(t, withSFTP+"sftp-port = 2222\nsftp-private-key-passphrase = \"THE-SECRET\"\n", map[string]string{"repo-sftp-user": "other"})
	require.NoError(t, err)
	want.Port, want.User, want.Passphrase = 2222, "other", "THE-SECRET"
	assert.Equal(t, &want, c.SFTP)
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("", "settings", c)
	assert.Contains(t, logs.String(), "repo-sftp-port=2222")
	assert.NotContains(t, logs.String(), "THE-SECRET")
}

func TestLoadSFTPErrors(t *testing.T) {
	for _, tt := range []struct {
		name, file string
		flags      map[string]string
		want       string
	}{
		{"missing settings", "[stanza.fb01.repo]\ntype = \"sftp\"\n", nil,
			"repo-path, repo-sftp-host, repo-sftp-user, repo-sftp-private-key-file, repo-sftp-known-hosts-file"},
		{"relative path", withSFTP, map[string]string{"repo-path": "backup"}, "--repo-path: must be an absolute path"},
		{"port", withSFTP + "sftp-port = 0\n", nil, "sftp-port: must be a port"},
		{"host", withSFTP, map[string]string{"repo-sftp-host": "h:22"}, "--repo-sftp-host: must be a host name"},
		{"local with sftp", withSFTP, map[string]string{"repo-type": "local"}, "it needs repo-type sftp"},
		{"s3 with sftp", withS3 + "sftp-host = \"h\"\n", nil, "sftp-host in the configuration file: it needs repo-type sftp"},
		{"sftp with s3", withSFTP + "s3-bucket = \"backups\"\n", nil, "it needs repo-type s3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadRepo(t, tt.file, tt.flags)
			require.ErrorContains(t, err, tt.want)
		})
	}
}
