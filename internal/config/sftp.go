package config

import (
	"fmt"
	"log/slog"
	"strconv"
)

// SFTP holds the settings of a repository on an SFTP server.
type SFTP struct {
	Host           string
	Port           int
	User           string
	PrivateKeyFile string
	Passphrase     Secret // of the private key; empty: it has none
	KnownHostsFile string
}

// logAttrs returns the settings to log, without the passphrase.
func (s *SFTP) logAttrs() []slog.Attr {
	return []slog.Attr{
		slog.String(sftpHost, s.Host),
		slog.Int(sftpPort, s.Port),
		slog.String(sftpUser, s.User),
		slog.String(sftpKeyFile, s.PrivateKeyFile),
		slog.String(sftpKnownHosts, s.KnownHostsFile),
	}
}

func buildSFTP(values map[string]string) (*SFTP, error) {
	port, err := strconv.Atoi(values[sftpPort])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sftpPort, err)
	}
	return &SFTP{
		Host: values[sftpHost], Port: port, User: values[sftpUser], PrivateKeyFile: values[sftpKeyFile],
		Passphrase: Secret(values[sftpPassphrase]), KnownHostsFile: values[sftpKnownHosts],
	}, nil
}
