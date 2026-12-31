package services

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	siloImage = "docker.io/pgsty/silo:RELEASE.2026-12-26T00-00-00Z"
	siloPort  = "9000/tcp"
	siloCerts = "/tmp/certs"
	// SiloRegion is the region of the server.
	SiloRegion = "us-east-1"
)

// Silo is a running S3 server, a fork of MinIO, with a certificate of a CA of
// its own for localhost and the names under it.
type Silo struct {
	Endpoint string // https://host:port, as the tests reach the server
	Key      string
	Secret   string
	CAFile   string // as the tests see it

	container testcontainers.Container
	folder    string
}

func (s *Silo) close(ctx context.Context) error {
	return errors.Join(testcontainers.TerminateContainer(s.container, testcontainers.StopContext(ctx)), os.RemoveAll(s.folder))
}

func startSilo(ctx context.Context) (_ *Silo, err error) {
	folder, err := os.MkdirTemp("", "fbvault-silo-")
	if err != nil {
		return nil, fmt.Errorf("make a folder: %w", err)
	}
	s := &Silo{Key: rand.Text(), Secret: rand.Text(), CAFile: filepath.Join(folder, "ca.crt"), folder: folder}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.close(context.WithoutCancel(ctx)))
		}
	}()
	ca, cert, key, err := newCertificate("localhost", "*.localhost")
	if err != nil {
		return nil, fmt.Errorf("make a certificate: %w", err)
	}
	if err := os.WriteFile(s.CAFile, ca, 0o600); err != nil {
		return nil, fmt.Errorf("write the CA: %w", err)
	}
	c, err := testcontainers.Run(ctx, siloImage,
		testcontainers.WithEnv(map[string]string{
			"MINIO_ROOT_USER": s.Key, "MINIO_ROOT_PASSWORD": s.Secret,
			"MINIO_DOMAIN": "localhost", // accept bucket.localhost too
		}),
		testcontainers.WithCmd("server", "--certs-dir", siloCerts, "/data"),
		testcontainers.WithExposedPorts(siloPort),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: bytes.NewReader(cert), ContainerFilePath: siloCerts + "/public.crt", FileMode: 0o644},
			testcontainers.ContainerFile{Reader: bytes.NewReader(key), ContainerFilePath: siloCerts + "/private.key", FileMode: 0o644},
		),
		testcontainers.WithWaitStrategy(wait.ForExec([]string{
			"curl", "-fsk", "https://localhost:9000/minio/health/ready",
		}).WithStartupTimeout(time.Minute)),
	)
	if c != nil {
		s.container = c
	}
	if err != nil {
		return nil, fmt.Errorf("start Silo: %w", err)
	}
	port, err := c.MappedPort(ctx, siloPort)
	if err != nil {
		return nil, fmt.Errorf("port of Silo: %w", err)
	}
	s.Endpoint = "https://" + net.JoinHostPort("localhost", port.Port())
	if err := s.exec(ctx, "mcli --insecure alias set silo https://localhost:9000 \"$1\" \"$2\"", s.Key, s.Secret); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Silo) exec(ctx context.Context, script string, arguments ...string) error {
	code, r, err := s.container.Exec(ctx, append([]string{"sh", "-c", script, "sh"}, arguments...), tcexec.Multiplexed())
	if err != nil {
		return fmt.Errorf("run a command on Silo: %w", err)
	}
	out, err := io.ReadAll(r)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit code %d: %s", code, out)
	}
	if err != nil {
		return fmt.Errorf("run a command on Silo: %w", err)
	}
	return nil
}

// NewBucket creates a bucket, and returns its name.
func (s *Silo) NewBucket(ctx context.Context) (string, error) {
	name := "test-" + strings.ToLower(rand.Text())
	return name, s.exec(ctx, "mcli --insecure mb \"silo/$1\"", name)
}

// newCertificate returns a CA, and a certificate with its key for some names,
// in PEM format.
func newCertificate(names ...string) (ca, cert, key []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	ownKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	from, to := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	authority := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Silo test CA"}, NotBefore: from, NotAfter: to,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	own := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: from, NotAfter: to,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caData, err := x509.CreateCertificate(rand.Reader, authority, authority, caKey.Public(), caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	ownData, err := x509.CreateCertificate(rand.Reader, own, authority, ownKey.Public(), caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyData, err := x509.MarshalPKCS8PrivateKey(ownKey)
	if err != nil {
		return nil, nil, nil, err
	}
	encode := func(kind string, data []byte) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data})
	}
	return encode("CERTIFICATE", caData), encode("CERTIFICATE", ownData), encode("PRIVATE KEY", keyData), nil
}
