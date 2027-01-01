package services

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"golang.org/x/crypto/ssh"
)

const (
	opensshPort = "22/tcp"
	// OpenSSHUser is the user of the server.
	OpenSSHUser = "fbvault"
	// The tests open many connections at once, some with a wrong key.
	opensshImage = `FROM docker.io/library/alpine:3.22
RUN apk add --no-cache openssh-server openssh-sftp-server && adduser -D ` + OpenSSHUser + ` && passwd -u ` + OpenSSHUser + `
CMD ["/usr/sbin/sshd", "-D", "-e", "-h", "/etc/ssh/test_key", "-o", "MaxStartups=200", "-o", "PerSourcePenalties=no", "-o", "AuthorizedKeysFile=/etc/ssh/test_users"]
`
)

// OpenSSH is a running SFTP server.
type OpenSSH struct {
	Host           string
	Port           string
	PrivateKeyFile string // of OpenSSHUser, as the tests see it
	KnownHostsFile string // with the key of the server, as the tests see it

	container testcontainers.Container
	folder    string
}

func (s *OpenSSH) close(ctx context.Context) error {
	return errors.Join(testcontainers.TerminateContainer(s.container, testcontainers.StopContext(ctx)), os.RemoveAll(s.folder))
}

func startOpenSSH(ctx context.Context) (_ *OpenSSH, err error) {
	folder, err := os.MkdirTemp("", "fbvault-openssh-")
	if err != nil {
		return nil, fmt.Errorf("make a folder: %w", err)
	}
	s := &OpenSSH{Host: "localhost", PrivateKeyFile: filepath.Join(folder, "id"), KnownHostsFile: filepath.Join(folder, "known_hosts"), folder: folder}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.close(context.WithoutCancel(ctx)))
		}
	}()
	userPublic, userPrivate, err := newSSHKey()
	if err != nil {
		return nil, fmt.Errorf("make the key of the user: %w", err)
	}
	hostPublic, hostPrivate, err := newSSHKey()
	if err != nil {
		return nil, fmt.Errorf("make the key of the server: %w", err)
	}
	build := filepath.Join(folder, "image")
	if err := errors.Join(os.Mkdir(build, 0o700), os.WriteFile(filepath.Join(build, "Dockerfile"), []byte(opensshImage), 0o600)); err != nil {
		return nil, fmt.Errorf("write the Dockerfile: %w", err)
	}
	c, err := testcontainers.Run(ctx, "",
		testcontainers.WithDockerfile(testcontainers.FromDockerfile{Context: build}),
		testcontainers.WithExposedPorts(opensshPort),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: bytes.NewReader(hostPrivate), ContainerFilePath: "/etc/ssh/test_key", FileMode: 0o600},
			testcontainers.ContainerFile{Reader: strings.NewReader(userPublic), ContainerFilePath: "/etc/ssh/test_users", FileMode: 0o644},
		),
		testcontainers.WithWaitStrategy(wait.ForListeningPort(opensshPort).WithStartupTimeout(time.Minute)),
	)
	if c != nil {
		s.container = c
	}
	if err != nil {
		return nil, fmt.Errorf("start OpenSSH: %w", err)
	}
	port, err := c.MappedPort(ctx, opensshPort)
	if err != nil {
		return nil, fmt.Errorf("port of OpenSSH: %w", err)
	}
	s.Port = port.Port()
	known := fmt.Sprintf("[%s]:%s %s", s.Host, s.Port, hostPublic)
	return s, errors.Join(os.WriteFile(s.PrivateKeyFile, userPrivate, 0o600), os.WriteFile(s.KnownHostsFile, []byte(known), 0o600))
}

// newSSHKey returns a key, the public part in the format of authorized_keys and
// the private one in PEM format.
func newSSHKey() (public string, private []byte, err error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		return "", nil, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", nil, err
	}
	return string(ssh.MarshalAuthorizedKey(sshPub)), pem.EncodeToMemory(block), nil
}
