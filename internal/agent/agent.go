// Package agent connects the machine of the repository with that of a Firebird
// server, where an agent runs: Server is the agent, and Client uses it.
//
// The protocol is HTTP/2 over TLS 1.3, where each side checks the certificate
// of the other. Each request has the version of the protocol, the stanza and
// its stanza-key in its headers, and each answer the version. An answer that is
// not a success has a JSON object with the error.
package agent

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"time"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

// protocol is the version of the protocol: a side refuses any other.
const protocol = "1"

const (
	protocolHeader = "Fbvault-Protocol"
	stanzaHeader   = "Fbvault-Stanza"
	keyHeader      = "Authorization" // the key in base64, since it may have any character
	keyScheme      = "Bearer "
)

// The requests. Their answers are JSON.
const (
	checkPath   = "/check"       // whether the agent serves the stanza
	versionPath = "/version"     // a string
	spoolPath   = "/spool/check" // nothing
	historyPath = "/history"     // []firebird.HistoryEntry
	cleanPath   = "/spool/clean" // nothing

	// The answers are data: see transfer.
	backupPath = "/backup" // with nbackup
	exportPath = "/export" // with gbak

	databasePath = "/database"        // a firebird.Database
	namePath     = "/database/name"   // the path of its file; it checks that the agent can read it
	headerPath   = "/database/header" // the firebird.BackupHeader of its file
	dataPath     = "/database/data"   // its file, as data, while it is locked
	unlockPath   = "/database/unlock" // nothing
	// The answer to a lock ends when the database is unlocked. If the request
	// ends before, the agent unlocks it.
	lockPath = "/database/lock"

	// The requests of a restore, which the agent refuses without allow-restore.
	allowedPath = "/restore/allowed" // nothing
	// A freeSpace. The agents up to 0.6.1 don't know it.
	freeSpacePath = "/restore/space"
	// The body is a backup, as data with a digest in the trailer. The answer is
	// its name, a string, and ends when the client discards the backup. If the
	// request ends before, the agent deletes it.
	receivePath        = "/restore/receive"
	receivedHeaderPath = "/restore/header"  // the firebird.BackupHeader of a received backup
	restorePath        = "/restore"         // nothing; the body is a restoreRequest
	discardPath        = "/restore/discard" // nothing

	nameParameter     = "name"
	logicalParameter  = "logical"
	databaseParameter = "database"
	levelParameter    = "level"
	compressParameter = "compress"
)

// freeSpace is the free space of the spool folder.
type freeSpace struct {
	Bytes int64 `json:"bytes"`
	Known bool  `json:"known"`
}

// restoreRequest asks to restore a database from backups that the agent has
// received, the full one first.
type restoreRequest struct {
	Database string   `json:"database"`
	Names    []string `json:"names"`
	Logical  bool     `json:"logical"` // it has only one name then
}

// Data is the body of an answer, compressed. The answer has the
// firebird.BackupHeader in a header, unless the backup is logical, and one of
// the trailers. Without either it is not complete.
const (
	backupHeader   = "Fbvault-Backup"
	digestTrailer  = "Fbvault-Digest"  // a storage.Digest
	failureTrailer = "Fbvault-Failure" // a failure
)

// failure is the body of an answer that is not a success.
type failure struct {
	Error string `json:"error"`
	// Kind tells the errors that the commands treat in their own way.
	Kind string `json:"kind,omitempty"`
}

// The kinds of failures.
const (
	kindRefused = "refused" // for firebird.Refused
	kindNoBase  = "no-base" // firebird.ErrNoBase, which is also refused
)

func newFailure(err error) failure {
	f := failure{Error: err.Error()}
	switch {
	case errors.Is(err, firebird.ErrNoBase):
		f.Kind = kindNoBase
	case firebird.Refused(err):
		f.Kind = kindRefused
	}
	return f
}

// remoteError is a failure of the other side.
type remoteError struct{ failure }

func (e remoteError) Error() string { return e.failure.Error }

// Is lets errors.Is find the errors that the kind stands for.
func (e remoteError) Is(target error) bool {
	switch target {
	case firebird.ErrNoBase:
		return e.Kind == kindNoBase
	case firebird.ErrRefused:
		return e.Kind == kindNoBase || e.Kind == kindRefused
	default:
		return false
	}
}

// Each side checks that the other one is there: after pingEvery without
// receiving anything it asks, and it closes the connection if there is no
// answer for pingTimeout.
const (
	pingEvery   = 15 * time.Second
	pingTimeout = 15 * time.Second
)

// loadTLS reads the certificate files of a side. prefix is that of its
// settings, for errors.
func loadTLS(endpoint config.Endpoint, prefix string) (tls.Certificate, *x509.CertPool, error) {
	pair, err := tls.LoadX509KeyPair(endpoint.CertFile, endpoint.KeyFile)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("read the certificate and its key (%scert-file, %skey-file): %w", prefix, prefix, err)
	}
	data, err := os.ReadFile(endpoint.CAFile)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("read the CA (%sca-file): %w", prefix, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return tls.Certificate{}, nil, fmt.Errorf("read the CA (%sca-file): %s: %w", prefix, endpoint.CAFile, errNoCertificate)
	}
	return pair, pool, nil
}

var errNoCertificate = errors.New("no certificate in PEM format")
