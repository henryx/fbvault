//go:build integration

package sftp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// testConfig returns the settings of the server that withservices started.
func testConfig(t *testing.T) Config {
	t.Helper()
	host := os.Getenv("TEST_SFTP_HOST")
	if host == "" {
		t.Skip("TEST_SFTP_HOST is not set")
	}
	port, err := strconv.Atoi(os.Getenv("TEST_SFTP_PORT"))
	require.NoError(t, err)
	return Config{
		Host: host, Port: port, User: os.Getenv("TEST_SFTP_USER"),
		PrivateKeyFile: os.Getenv("TEST_SFTP_PRIVATE_KEY_FILE"), KnownHostsFile: os.Getenv("TEST_SFTP_KNOWN_HOSTS_FILE"),
	}
}

func testClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, c.Close()) })
	return c
}

func TestFiles(t *testing.T) {
	c := testClient(t, testConfig(t))
	ctx := t.Context()
	folder := "test-" + rand.Text() + "/a b/ü"
	_, err := c.ModTimes(ctx, folder)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.NoError(t, c.MkdirAll(ctx, folder))
	require.NoError(t, c.MkdirAll(ctx, folder), "it exists")

	written, err := c.WriteNew(ctx, folder+"/1", []byte("one"))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), written, time.Minute)
	_, err = c.WriteNew(ctx, folder+"/1", []byte("two"))
	require.Error(t, err)
	require.NoError(t, c.Link(ctx, folder+"/1", folder+"/2"))
	_, err = c.WriteNew(ctx, folder+"/3", []byte("three"))
	require.NoError(t, err)
	require.Error(t, c.Link(ctx, folder+"/3", folder+"/2"), "it never replaces a file")
	data, err := c.ReadFile(ctx, folder+"/2")
	require.NoError(t, err)
	assert.Equal(t, "one", string(data))

	require.NoError(t, c.Remove(ctx, folder+"/1"))
	require.ErrorIs(t, c.Remove(ctx, folder+"/1"), fs.ErrNotExist)
	_, err = c.ReadFile(ctx, folder+"/1")
	require.ErrorIs(t, err, fs.ErrNotExist)
	times, err := c.ModTimes(ctx, folder)
	require.NoError(t, err)
	assert.Len(t, times, 2)
	assert.Equal(t, written, times["2"])
}

func TestConnectAgain(t *testing.T) {
	c := testClient(t, testConfig(t))
	require.NoError(t, c.MkdirAll(t.Context(), "."))
	first := c.connected()
	require.NoError(t, first.ssh.Close(), "the connection is lost")
	_ = c.MkdirAll(t.Context(), ".") // it finds out
	require.NoError(t, c.MkdirAll(t.Context(), "."))
	assert.NotSame(t, first, c.connected())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.MkdirAll(ctx, "."), context.Canceled)
	require.NoError(t, c.MkdirAll(t.Context(), "."))
}

// writeKey writes a new private key, and returns its file and its public key.
func writeKey(t *testing.T, passphrase string) (string, ssh.PublicKey) {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "", []byte(passphrase))
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "id")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(block), 0o600))
	sshPublic, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	return file, sshPublic
}

func TestRefused(t *testing.T) {
	cfg := testConfig(t)
	const passphrase = "s3cret-passphrase"
	otherKey, otherPublic := writeKey(t, passphrase)
	hosts := func(line string) string {
		file := filepath.Join(t.TempDir(), "known_hosts")
		require.NoError(t, os.WriteFile(file, []byte(line), 0o600))
		return file
	}
	address := "[" + cfg.Host + "]:" + strconv.Itoa(cfg.Port)
	for name, tt := range map[string]struct {
		change func(*Config)
		want   string
	}{
		"key of the user": {func(c *Config) { c.PrivateKeyFile, c.Passphrase = otherKey, passphrase }, "unable to authenticate"},
		"unknown server":  {func(c *Config) { c.KnownHostsFile = hosts("") }, "key is unknown"},
		"another server":  {func(c *Config) { c.KnownHostsFile = hosts(knownhosts.Line([]string{address}, otherPublic)) }, "key mismatch"},
		"nobody listens":  {func(c *Config) { c.Port = 1 }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := cfg
			tt.change(&cfg)
			c := testClient(t, cfg)
			err := c.MkdirAll(t.Context(), ".")
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), passphrase)
		})
	}
	cfg.PrivateKeyFile, cfg.Passphrase = otherKey, "wr0ng"
	_, err := New(cfg)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "wr0ng")
}

func TestTransfer(t *testing.T) {
	c := testClient(t, testConfig(t))
	ctx := t.Context()
	folder := "test-" + rand.Text()
	require.NoError(t, c.MakeFolder(ctx, folder+"/new"))
	data := make([]byte, 5<<20+17)
	_, _ = rand.Read(data)
	for name, content := range map[string][]byte{"large": data, "small": []byte("x"), "empty": nil} {
		require.NoError(t, c.Upload(ctx, folder+"/new/"+name, io.MultiReader(bytes.NewReader(content))))
	}
	require.NoError(t, c.Rename(ctx, folder+"/new", folder+"/done"))
	for name, content := range map[string][]byte{"large": data, "small": []byte("x"), "empty": nil} {
		r, err := c.Open(ctx, folder+"/done/"+name)
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		assert.True(t, bytes.Equal(content, got), name)
	}
	r, err := c.Open(ctx, folder+"/done/large")
	require.NoError(t, err)
	_, err = io.ReadFull(r, make([]byte, 10))
	require.NoError(t, err)
	require.NoError(t, r.Close(), "before the end")
	_, err = c.Open(ctx, folder+"/done/nosuch")
	require.ErrorIs(t, err, fs.ErrNotExist)

	require.NoError(t, c.Replace(ctx, folder+"/file", []byte("one")))
	require.NoError(t, c.Replace(ctx, folder+"/file", []byte("two")))
	got, err := c.Read(ctx, folder+"/file")
	require.NoError(t, err)
	assert.Equal(t, "two", string(got))
	files, folders, err := c.ReadDir(ctx, folder)
	require.NoError(t, err)
	assert.Equal(t, []string{"file"}, files)
	assert.Equal(t, []string{"done"}, folders)
	require.Error(t, c.RemoveFolder(ctx, folder), "it is not empty")
	require.NoError(t, c.RemoveAll(ctx, folder))
	require.NoError(t, c.RemoveAll(ctx, folder), "it is not there")
	exists, err := c.Exists(ctx, folder)
	require.NoError(t, err)
	assert.False(t, exists)
}

// TestSilentServer cuts the network without closing the connection.
func TestSilentServer(t *testing.T) {
	cfg := testConfig(t)
	var listening net.ListenConfig
	listener, err := listening.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	silent := make(chan struct{})
	address := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	// It ends with the connections, at the end of the test.
	go func() {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		server, err := new(net.Dialer).DialContext(t.Context(), "tcp", address)
		if err != nil {
			return
		}
		go func() { _, _ = io.Copy(server, client) }()
		buffer := make([]byte, 1<<16)
		for {
			n, err := server.Read(buffer)
			if err != nil {
				return
			}
			select {
			case <-silent: // it reads, but passes nothing on
			default:
				_, _ = client.Write(buffer[:n])
			}
		}
	}()
	known, err := os.ReadFile(cfg.KnownHostsFile)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(file, []byte(strings.Replace(string(known), ":"+strconv.Itoa(cfg.Port), ":"+port, 1)), 0o600))
	cfg.KnownHostsFile = file
	cfg.Port, err = strconv.Atoi(port)
	require.NoError(t, err)
	c := testClient(t, cfg)
	require.NoError(t, c.MkdirAll(t.Context(), "."))
	go c.connected().keepAlive(10*time.Millisecond, 2*time.Second)
	time.Sleep(500 * time.Millisecond)
	require.NoError(t, c.MkdirAll(t.Context(), "."), "it answers")
	close(silent)
	start := time.Now()
	err = c.MkdirAll(t.Context(), ".")
	require.Error(t, err)
	assert.True(t, lost(err), err)
	assert.Less(t, time.Since(start), 10*time.Second)
}
