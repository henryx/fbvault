//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// authority is a CA that signs the certificates of a test.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string
}

func writePEM(t *testing.T, kind string, data []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "file.pem")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0o600))
	return file
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	data, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(data)
	require.NoError(t, err)
	return &authority{cert, key, writePEM(t, "CERTIFICATE", data)}
}

// issue returns the files of a certificate for a host, and of its key.
func (a *authority) issue(t *testing.T, host string) (cert, key string) {
	t.Helper()
	own, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	data, err := x509.CreateCertificate(rand.Reader, template, a.cert, own.Public(), a.key)
	require.NoError(t, err)
	keyData, err := x509.MarshalPKCS8PrivateKey(own)
	require.NoError(t, err)
	return writePEM(t, "CERTIFICATE", data), writePEM(t, "PRIVATE KEY", keyData)
}

// clientTLS returns the configuration of a client, without a certificate if
// cert is empty.
func (a *authority) clientTLS(t *testing.T, cert, key string) *tls.Config {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(a.cert)
	c := &tls.Config{RootCAs: roots, ServerName: "localhost", NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		require.NoError(t, err)
		c.Certificates = []tls.Certificate{pair}
	}
	return c
}

// log is a buffer that a command writes while the test reads it.
type log struct {
	mu     sync.Mutex // protects buffer
	buffer bytes.Buffer
}

func (l *log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(p)
}

func (l *log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

// agent is a running fbvault agent, which serves the stanza sales; local has no
// key.
type agent struct {
	port  string
	args  []string
	log   *log
	cmd   *exec.Cmd
	ended chan struct{}
}

func freePort(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, listener.Close()) }()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return port
}

func startAgent(t *testing.T, ca, cert, key string) *agent {
	t.Helper()
	return startAgentWith(t, ca, cert, key, fmt.Sprintf(`[stanza.sales]
stanza-key = %q
sql-dsn = "u@localhost"
spool-path = "/s"
[stanza.local]
sql-dsn = "u@localhost"
spool-path = "/s"
`, stanzaKey))
}

// startAgentWith starts an agent whose file has the tables stanzas.
func startAgentWith(t *testing.T, ca, cert, key, stanzas string) *agent {
	t.Helper()
	config := writeConfig(t, fmt.Sprintf(`log-level = "debug"
[tls-agent]
ca-file = %q
cert-file = %q
key-file = %q
%s`, ca, cert, key, stanzas))
	a := &agent{port: freePort(t)}
	a.args = []string{"-C", config, "agent", "--tls-agent-port", a.port}
	a.start(t)
	return a
}

// start starts the agent, or starts it again after it has ended.
func (a *agent) start(t *testing.T) {
	t.Helper()
	a.log, a.ended = &log{}, make(chan struct{})
	a.cmd = command(t, nil, a.args...)
	a.cmd.Stderr = a.log
	cmd, ended := a.cmd, a.ended
	require.NoError(t, a.cmd.Start())
	// It ends when the command does: at the latest, killed by the cleanup.
	go func() { defer close(ended); _ = cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
	require.Eventually(t, func() bool { return strings.Contains(a.log.String(), "agent started") }, 10*time.Second, 10*time.Millisecond, a.log)
}

// clientArgs are the flags of a command that uses an agent.
func clientArgs(t *testing.T, port, ca, cert, key string, more ...string) []string {
	t.Helper()
	return append([]string{"-C", writeConfig(t, ""), "-R", t.TempDir(), "-N", "sales", "-K", stanzaKey, "-H", "localhost", "-O", port,
		"-S", ca, "-I", cert, "-Y", key}, more...)
}

func TestAgentConnection(t *testing.T) {
	t.Parallel()
	ca := newAuthority(t)
	cert, key := ca.issue(t, "localhost")
	a := startAgent(t, ca.file, cert, key)
	clientCert, clientKey := ca.issue(t, "repository")
	assert.Contains(t, a.log.String(), "sales", "it says what it serves")

	for _, command := range [][]string{
		{"restore", "--db", "Sales"},
	} {
		r := fbvault(t, append(clientArgs(t, a.port, ca.file, clientCert, clientKey), command...)...)
		assert.Equal(t, 1, r.code, command)
		assert.Contains(t, r.stderr, noRestores, command)
	}
	logs(t, a, "refused a restore")
	assert.NotContains(t, a.log.String(), "/spool/clean")

	// The three have the same error.
	const refused = "it doesn't serve this stanza, or the stanza-key is wrong"
	for name, flags := range map[string][]string{
		"unknown stanza":       {"-N", "nosuch"},
		"stanza without a key": {"-N", "local"},
		"wrong key":            {"-K", strings.Repeat("wrong", 8)},
	} {
		r := fbvault(t, append(clientArgs(t, a.port, ca.file, clientCert, clientKey, flags...), "restore", "--db", "Sales")...)
		assert.Equal(t, 1, r.code, name)
		assert.Contains(t, r.stderr, refused, name)
		assert.NotContains(t, r.stderr, noRestores, name)
	}
	for _, line := range []string{"stanza=nosuch known-stanza=false", "stanza=local known-stanza=false", "stanza=sales known-stanza=true"} {
		logs(t, a, line)
	}
	assert.NotContains(t, a.log.String(), password)
	assert.NotContains(t, a.log.String(), base64.StdEncoding.EncodeToString([]byte(stanzaKey)))
}

// logs waits until the agent logs something: when a client has its answer, the
// log may still be on its way to the test. Call it also before a check that
// something is not in the log.
func logs(t *testing.T, a *agent, want string) {
	t.Helper()
	assert.Eventually(t, func() bool { return strings.Contains(a.log.String(), want) }, 5*time.Second, 10*time.Millisecond, want)
}

func TestAgentCertificates(t *testing.T) {
	t.Parallel()
	ca, other := newAuthority(t), newAuthority(t)
	cert, key := ca.issue(t, "localhost")
	a := startAgent(t, ca.file, cert, key)
	clientCert, clientKey := ca.issue(t, "repository")
	run := func(t *testing.T, args []string) result {
		t.Helper()
		r := fbvault(t, append(args, "restore", "--db", "Sales")...)
		assert.Equal(t, 1, r.code)
		assert.NotContains(t, r.stderr, noRestores)
		return r
	}
	t.Run("client of another CA", func(t *testing.T) {
		otherCert, otherKey := other.issue(t, "repository")
		assert.Contains(t, run(t, clientArgs(t, a.port, ca.file, otherCert, otherKey)).stderr, "refused the certificate of this machine")
		logs(t, a, "unknown authority")
	})
	t.Run("client without a certificate", func(t *testing.T) {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: ca.clientTLS(t, "", ""), ForceAttemptHTTP2: true}}
		_, err := request(t, client, a.port, "1") //nolint:bodyclose // there is none
		require.Error(t, err)
		logs(t, a, "didn't provide a certificate")
	})
	t.Run("agent of another CA", func(t *testing.T) {
		r := run(t, clientArgs(t, a.port, other.file, clientCert, clientKey))
		assert.Contains(t, r.stderr, "unknown authority")
		assert.NotContains(t, r.stderr, "refused the certificate")
	})
	t.Run("agent of another address", func(t *testing.T) {
		wrongCert, wrongKey := ca.issue(t, "hr.example.com")
		wrong := startAgent(t, ca.file, wrongCert, wrongKey)
		assert.Contains(t, run(t, clientArgs(t, wrong.port, ca.file, clientCert, clientKey)).stderr, "not localhost")
	})
	t.Run("missing file", func(t *testing.T) {
		assert.Contains(t, run(t, clientArgs(t, a.port, ca.file, "/nosuch", clientKey)).stderr, "agent-cert-file")
	})
	t.Run("no agent", func(t *testing.T) {
		assert.Contains(t, run(t, clientArgs(t, freePort(t), ca.file, clientCert, clientKey)).stderr, "connection refused")
	})
}

// request asks an agent whether it serves sales, in a version of the protocol.
func request(t *testing.T, client *http.Client, port, protocol string) (*http.Response, error) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://localhost:"+port+"/check", nil)
	require.NoError(t, err)
	r.Header.Set("Fbvault-Protocol", protocol)
	r.Header.Set("Fbvault-Stanza", "sales")
	r.Header.Set("Authorization", "Bearer "+base64.StdEncoding.EncodeToString([]byte(stanzaKey)))
	return client.Do(r)
}

func TestAgentProtocol(t *testing.T) {
	t.Parallel()
	ca := newAuthority(t)
	cert, key := ca.issue(t, "localhost")
	clientCert, clientKey := ca.issue(t, "repository")

	a := startAgent(t, ca.file, cert, key)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: ca.clientTLS(t, clientCert, clientKey), ForceAttemptHTTP2: true}}
	for protocol, want := range map[string]int{"1": http.StatusNoContent, "2": http.StatusBadRequest, "": http.StatusBadRequest} {
		response, err := request(t, client, a.port, protocol)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		assert.Equal(t, want, response.StatusCode, "protocol %q: %s", protocol, body)
		assert.Equal(t, 2, response.ProtoMajor)
	}

	// An agent of a later version.
	pair, err := tls.LoadX509KeyPair(cert, key)
	require.NoError(t, err)
	listener := listen(t)
	server := &http.Server{
		ReadHeaderTimeout: time.Minute, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Fbvault-Protocol", "2")
			w.WriteHeader(http.StatusNoContent)
		}),
	}
	// It ends when the cleanup closes the server.
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	r := fbvault(t, append(clientArgs(t, port, ca.file, clientCert, clientKey), "restore", "--db", "Sales")...)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "protocol 2")
	assert.Contains(t, r.stderr, "same version of FBVault")
}

func dialAgent(t *testing.T, port string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "localhost:"+port)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The agent closes the connections that send nothing, or stop.
func TestAgentSilentClients(t *testing.T) {
	t.Parallel()
	ca := newAuthority(t)
	cert, key := ca.issue(t, "localhost")
	clientCert, clientKey := ca.issue(t, "repository")
	a := startAgent(t, ca.file, cert, key)

	for name, open := range map[string]func(t *testing.T) net.Conn{
		"nothing": func(t *testing.T) net.Conn { return dialAgent(t, a.port) },
		"part of a handshake": func(t *testing.T) net.Conn {
			conn := dialAgent(t, a.port)
			_, err := conn.Write([]byte{0x16, 0x03, 0x01})
			require.NoError(t, err)
			return conn
		},
		"only the handshake": func(t *testing.T) net.Conn {
			conn := tls.Client(dialAgent(t, a.port), ca.clientTLS(t, clientCert, clientKey))
			require.NoError(t, conn.HandshakeContext(t.Context()))
			return conn
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn := open(t)
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(30*time.Second)))
			_, err := io.Copy(io.Discard, conn)
			require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "it keeps the connection")
			r := fbvault(t, append(clientArgs(t, a.port, ca.file, clientCert, clientKey), "restore", "--db", "Sales")...)
			assert.Contains(t, r.stderr, noRestores, "it still works")
		})
	}
}

func TestAgentStops(t *testing.T) {
	t.Parallel()
	ca := newAuthority(t)
	cert, key := ca.issue(t, "localhost")
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		a := startAgent(t, ca.file, cert, key)
		dialAgent(t, a.port) // it doesn't wait for this one
		require.NoError(t, a.cmd.Process.Signal(signal))
		select {
		case <-a.ended:
		case <-time.After(10 * time.Second):
			t.Fatal("it still runs")
		}
		assert.Equal(t, 0, a.cmd.ProcessState.ExitCode(), a.log)
		assert.Contains(t, a.log.String(), "agent stopped")
		assert.NotContains(t, a.log.String(), "level=ERROR")
	}

	// The port is taken, until the end of the test.
	listener := listen(t)
	defer func() { assert.NoError(t, listener.Close()) }()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	cmd := command(t, nil, "-C", writeConfig(t, "[stanza.sales]\nstanza-key = \""+stanzaKey+"\"\nsql-dsn = \"u@h\"\nspool-path = \"/s\"\n"),
		"agent", "-a", "127.0.0.1", "-p", port, "-s", ca.file, "-i", cert, "-y", key)
	// If it starts all the same, it would run forever.
	timer := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Equal(t, 1, cmd.ProcessState.ExitCode())
	assert.Contains(t, string(output), "address already in use")
}
