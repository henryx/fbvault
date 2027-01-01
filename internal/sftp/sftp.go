// Package sftp is a client of an SFTP server, such as OpenSSH.
package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	// connectLimit is how long the connection and the login may take.
	connectLimit = 30 * time.Second
	// aliveEvery is how often to ask the server whether it is there, and
	// aliveLimit how long it may take to answer: a slow upload delays it.
	aliveEvery = 15 * time.Second
	aliveLimit = 2 * time.Minute
	// attempts is how many times in a row to try what a lost connection stops.
	attempts = 4
)

// extensions are those of OpenSSH that FBVault needs: for the locks, to replace
// a file, and to keep it after a crash of the server.
var extensions = []string{"hardlink@openssh.com", "posix-rename@openssh.com", "fsync@openssh.com"}

// lostError is an error of the connection, rather than of the server: another
// connection may work.
type lostError struct{ error }

func (e lostError) Unwrap() error { return e.error }

func lost(err error) bool { return errors.As(err, new(lostError)) }

// connectionError wraps in a lostError an error that is of the network.
func connectionError(err error) error {
	var network net.Error
	if errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return lostError{err}
	}
	return err
}

// Config is how to reach a server.
type Config struct {
	Host           string
	Port           int
	User           string
	PrivateKeyFile string
	Passphrase     string // of the private key; empty: it has none
	KnownHostsFile string // the accepted keys of the server, in the format of OpenSSH
}

// Client is a client of a server. It connects when a method needs it, and again
// if the connection is lost. If a context ends during a request, it closes the
// connection, and the other requests fail too. It is safe for concurrent use.
type Client struct {
	address string
	config  *ssh.ClientConfig

	connecting chan struct{} // holds an element while a method connects
	mu         sync.Mutex    // protects current
	current    *connection
}

type connection struct {
	ssh  *ssh.Client
	sftp *sftp.Client
}

func (c *connection) close() error {
	// The first ends the second, which then says that it is closed.
	err := c.ssh.Close()
	_ = c.sftp.Close()
	return err
}

// New returns a client, without connecting.
func New(c Config) (*Client, error) {
	data, err := os.ReadFile(c.PrivateKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read the private key: %w", err)
	}
	var key ssh.Signer
	if c.Passphrase == "" {
		key, err = ssh.ParsePrivateKey(data)
	} else {
		key, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(c.Passphrase))
	}
	if err != nil {
		return nil, fmt.Errorf("private key %s: %w", c.PrivateKeyFile, err)
	}
	known, err := knownhosts.New(c.KnownHostsFile)
	if err != nil {
		return nil, fmt.Errorf("read the known hosts: %w", err)
	}
	address := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	return &Client{
		address: address,
		config: &ssh.ClientConfig{
			User: c.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)},
			HostKeyCallback: known, HostKeyAlgorithms: hostKeyAlgorithms(known, address),
		},
		connecting: make(chan struct{}, 1),
	}, nil
}

// hostKeyAlgorithms returns those of the known keys of a server, so that it
// doesn't show a key of another type, which would be refused.
func hostKeyAlgorithms(known ssh.HostKeyCallback, address string) []string {
	// No server has this key, and the error lists the known ones.
	var unknown *knownhosts.KeyError
	if !errors.As(known(address, &net.TCPAddr{}, noKey{}), &unknown) {
		return nil
	}
	var algorithms []string
	for _, k := range unknown.Want {
		if t := k.Key.Type(); t == ssh.KeyAlgoRSA {
			algorithms = append(algorithms, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			algorithms = append(algorithms, t)
		}
	}
	return algorithms
}

type noKey struct{}

func (noKey) Type() string                        { return "none" }
func (noKey) Marshal() []byte                     { return []byte("none") }
func (noKey) Verify([]byte, *ssh.Signature) error { return errors.New("not a key") }

// Close closes the connection. A later call of a method opens another.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == nil {
		return nil
	}
	err := c.current.close()
	c.current = nil
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close the connection to the SFTP server: %w", err)
	}
	return nil
}

// drop forgets a connection that doesn't work any more.
func (c *Client) drop(broken *connection) {
	c.mu.Lock()
	if c.current == broken {
		c.current = nil
	}
	c.mu.Unlock()
	_ = broken.close() // it is broken
}

func (c *Client) connected() *connection {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

// connect returns the connection, which it opens if there is none.
func (c *Client) connect(ctx context.Context) (*connection, error) {
	select {
	case c.connecting <- struct{}{}:
		defer func() { <-c.connecting }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if open := c.connected(); open != nil {
		return open, nil
	}
	ctx, cancel := context.WithTimeout(ctx, connectLimit)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", c.address)
	if err != nil {
		return nil, lostError{err}
	}
	// The login has no context: closing the connection ends it.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	open, err := login(conn, c.address, c.config)
	if !stop() && err == nil {
		err = lostError{errors.Join(ctx.Err(), open.close())}
	}
	if err != nil {
		return nil, connectionError(err)
	}
	go open.keepAlive(aliveEvery, aliveLimit)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = open
	return open, nil
}

func login(conn net.Conn, address string, config *ssh.ClientConfig) (*connection, error) {
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		return nil, errors.Join(err, ignoreClosed(conn.Close()))
	}
	open := &connection{ssh: ssh.NewClient(sshConn, channels, requests)}
	if open.sftp, err = sftp.NewClient(open.ssh); err != nil {
		return nil, errors.Join(fmt.Errorf("start SFTP: %w", err), ignoreClosed(open.ssh.Close()))
	}
	for _, name := range extensions {
		if _, ok := open.sftp.HasExtension(name); !ok {
			return nil, errors.Join(fmt.Errorf("the server lacks the SFTP extension %s, which FBVault needs: use OpenSSH", name), ignoreClosed(open.close()))
		}
	}
	return open, nil
}

// keepAlive asks the server now and then whether it is there, and closes the
// connection if it doesn't answer within limit. It ends when the connection is
// closed.
func (c *connection) keepAlive(every, limit time.Duration) {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = c.ssh.Wait() // why it ended is in the error of the requests
	}()
	for {
		select {
		case <-closed:
			return
		case <-time.After(every):
		}
		silent := time.AfterFunc(limit, func() { _ = c.close() })
		_, _, _ = c.ssh.SendRequest("keepalive@openssh.com", true, nil) // any answer will do
		silent.Stop()
	}
}

func ignoreClosed(err error) error {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// do runs a request, whose result must be used only if the error is nil. It
// never sends it twice.
func do[T any](ctx context.Context, c *Client, request func(*sftp.Client) (T, error)) (T, error) {
	var none T
	open, err := c.connect(ctx)
	if err != nil {
		return none, fmt.Errorf("SFTP server %s: %w", c.address, err)
	}
	type answer struct {
		result T
		err    error
	}
	answers := make(chan answer, 1)
	// It ends with the request, at the latest when drop closes the connection.
	go func() {
		result, err := request(open.sftp)
		answers <- answer{result, err}
	}()
	select {
	case <-ctx.Done():
		c.drop(open)
		return none, fmt.Errorf("SFTP server %s: %w", c.address, ctx.Err())
	case a := <-answers:
		if a.err == nil {
			return a.result, nil
		}
		// Unless the server refused the request, the connection is lost.
		var status *sftp.StatusError
		refused := errors.As(a.err, &status) && status.FxCode() != sftp.ErrSSHFxConnectionLost
		if !refused && !errors.Is(a.err, fs.ErrNotExist) && !errors.Is(a.err, fs.ErrPermission) && !errors.Is(a.err, fs.ErrExist) {
			c.drop(open)
			a.err = lostError{a.err}
		}
		return none, fmt.Errorf("SFTP server %s: %w", c.address, a.err)
	}
}

// pause waits before another attempt, longer each time. It returns false if the
// context ends.
func pause(ctx context.Context, attempt int) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(500 * time.Millisecond << attempt):
		return true
	}
}

// again is do for a request that can be sent twice: it tries again if the
// connection is lost.
func again[T any](ctx context.Context, c *Client, request func(*sftp.Client) (T, error)) (result T, err error) {
	for attempt := range attempts {
		if result, err = do(ctx, c, request); !lost(err) || attempt == attempts-1 || !pause(ctx, attempt) {
			break
		}
	}
	return result, err
}

// ModTimes returns the files in a folder, and when each was written, by the
// clock of the server, in seconds.
func (c *Client) ModTimes(ctx context.Context, folder string) (map[string]time.Time, error) {
	return do(ctx, c, func(s *sftp.Client) (map[string]time.Time, error) {
		entries, err := s.ReadDir(folder)
		if err != nil {
			return nil, err
		}
		times := make(map[string]time.Time, len(entries))
		for _, e := range entries {
			if !e.IsDir() {
				times[e.Name()] = e.ModTime()
			}
		}
		return times, nil
	})
}

// ReadFile returns the content of a small file.
func (c *Client) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return do(ctx, c, func(s *sftp.Client) ([]byte, error) { return readFile(s, path) })
}

func readFile(s *sftp.Client, path string) (_ []byte, err error) {
	f, err := s.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(f)
}

// WriteNew writes a file that must not exist, and returns when it was written,
// by the clock of the server, in seconds.
func (c *Client) WriteNew(ctx context.Context, path string, data []byte) (time.Time, error) {
	return do(ctx, c, func(s *sftp.Client) (_ time.Time, err error) {
		f, err := s.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return time.Time{}, err
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		if _, err := f.Write(data); err != nil {
			return time.Time{}, err
		}
		info, err := f.Stat()
		if err != nil {
			return time.Time{}, err
		}
		return info.ModTime(), nil
	})
}

// Link makes a hard link to a file. It fails if there is something at path, but
// the error doesn't tell it from others.
func (c *Client) Link(ctx context.Context, existing, path string) error {
	return c.run(ctx, func(s *sftp.Client) error { return s.Link(existing, path) })
}

// Remove deletes a file.
func (c *Client) Remove(ctx context.Context, path string) error {
	return c.run(ctx, func(s *sftp.Client) error { return s.Remove(path) })
}

// MkdirAll makes a folder and those that it is in, if they are missing.
func (c *Client) MkdirAll(ctx context.Context, folder string) error {
	return c.run(ctx, func(s *sftp.Client) error { return s.MkdirAll(folder) })
}

func (c *Client) run(ctx context.Context, request func(*sftp.Client) error) error {
	_, err := do(ctx, c, func(s *sftp.Client) (struct{}, error) { return struct{}{}, request(s) })
	return err
}
