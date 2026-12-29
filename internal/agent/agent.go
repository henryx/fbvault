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

	databaseParameter = "database"
)

// failure is the body of an answer that is not a success.
type failure struct {
	Error string `json:"error"`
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
