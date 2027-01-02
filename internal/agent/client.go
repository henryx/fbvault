package agent

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

const (
	// connectTimeout limits the time to connect to an agent, and that of the TLS
	// handshake.
	connectTimeout = 30 * time.Second
	// checkTimeout limits the time of Connect.
	checkTimeout = time.Minute

	maxFailure = 64 * 1024
	maxAnswer  = 256 * 1024 * 1024
)

// Client uses the agent of a stanza. It is safe for concurrent use.
type Client struct {
	http    *http.Client
	address string // host:port
	stanza  string
	key     config.Secret
	// How the agent compresses the data that it sends.
	compressType string

	mu   sync.Mutex     // protects the fields below
	held map[any]func() // ends the request that keeps a database locked, or a backup on the agent
	lost bool           // the agent didn't answer a request to discard a backup
}

// NewClient returns a client of the agent of the stanza of cfg, which must have
// one. It doesn't connect.
func NewClient(cfg *config.Config) (*Client, error) {
	pair, agents, err := loadTLS(*cfg.Agent, "agent-")
	if err != nil {
		return nil, err
	}
	protocols := &http.Protocols{}
	protocols.SetHTTP2(true)
	return &Client{
		http: &http.Client{
			// No proxy: this is a connection between two known machines.
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: connectTimeout}).DialContext,
				TLSHandshakeTimeout: connectTimeout,
				Protocols:           protocols,
				HTTP2:               &http.HTTP2Config{SendPingTimeout: pingEvery, PingTimeout: pingTimeout},
				TLSClientConfig: &tls.Config{
					MinVersion:   tls.VersionTLS13,
					Certificates: []tls.Certificate{pair},
					RootCAs:      agents,
					ServerName:   cfg.Agent.Address,
				},
			},
			// An agent never redirects.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		address: net.JoinHostPort(cfg.Agent.Address, strconv.Itoa(cfg.Agent.Port)),
		stanza:  cfg.Stanza,
		key:     cfg.StanzaKey,

		compressType: cfg.CompressType,
		held:         make(map[any]func()),
	}, nil
}

// Connect checks that the agent answers, and that it serves the stanza. The
// other methods work without it, but it explains more errors.
func (c *Client) Connect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	response, err := c.do(ctx, http.MethodGet, checkPath, nil)
	if mayBeRefused(err) {
		return fmt.Errorf("%w: it may have refused the certificate of this machine (agent-cert-file): its log says why", err)
	}
	if err != nil {
		return err
	}
	if err := response.Body.Close(); err != nil {
		return c.wrap(err)
	}
	return nil
}

// Version returns the version of the server.
func (c *Client) Version(ctx context.Context) (version string, err error) {
	err = c.call(ctx, http.MethodGet, versionPath, &version)
	return version, err
}

// Check checks that the server and the agent can use each other's files in the
// spool folder.
func (c *Client) Check(ctx context.Context) error {
	return c.post(ctx, spoolPath)
}

// History returns the runs of nbackup that Firebird recorded in a database.
func (c *Client) History(ctx context.Context, database string) (history []firebird.HistoryEntry, err error) {
	err = c.call(ctx, http.MethodGet, onDatabase(historyPath, database), &history)
	return history, err
}

// onDatabase returns the path of a request with a database, and with other
// parameters, each a name and a value.
func onDatabase(path, database string, parameters ...string) string {
	query := url.Values{databaseParameter: {database}}
	for i := 0; i+1 < len(parameters); i += 2 {
		query.Set(parameters[i], parameters[i+1])
	}
	return path + "?" + query.Encode()
}

// post sends a request whose answer is nothing.
func (c *Client) post(ctx context.Context, path string) error {
	var nothing any
	return c.call(ctx, http.MethodPost, path, &nothing)
}

// Clean deletes the files that a killed agent left in the spool folder.
func (c *Client) Clean(ctx context.Context) error { return c.post(ctx, cleanPath) }

// Backup makes a backup of a level of a database, and returns its data, which
// arrives as it is read. The agent deletes its file.
func (c *Client) Backup(ctx context.Context, database string, level int) (firebird.File, error) {
	path := onDatabase(backupPath, database, levelParameter, strconv.Itoa(level), compressParameter, c.compressType)
	return c.receiveFile(ctx, http.MethodPost, path, "the backup of "+database)
}

// Export makes a logical backup of a database, and returns its data as Backup
// does.
func (c *Client) Export(ctx context.Context, database string) (firebird.File, error) {
	path := onDatabase(exportPath, database, compressParameter, c.compressType)
	return c.receiveFile(ctx, http.MethodPost, path, "the backup of "+database)
}

// receiveFile is receive with an interface, which is nil after an error.
func (c *Client) receiveFile(ctx context.Context, method, path, name string) (firebird.File, error) {
	t, err := c.receive(ctx, method, path, name)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// Database describes a database.
func (c *Client) Database(ctx context.Context, database string) (d firebird.Database, err error) {
	err = c.call(ctx, http.MethodGet, onDatabase(databasePath, database), &d)
	return d, err
}

// OpenDatabase checks that the agent can read the file of a database, which it
// then returns. Its data arrives as it is read, and only while LockDatabase
// keeps the database locked.
func (c *Client) OpenDatabase(ctx context.Context, database firebird.Database) (firebird.File, error) {
	var name string
	if err := c.call(ctx, http.MethodGet, onDatabase(namePath, database.Name), &name); err != nil {
		return nil, err
	}
	return &remoteDatabase{
		name: name,
		header: func() (h firebird.BackupHeader, err error) {
			err = c.call(ctx, http.MethodGet, onDatabase(headerPath, database.Name), &h)
			return h, err
		},
		open: func() (*transfer, error) {
			return c.receive(ctx, http.MethodGet, onDatabase(dataPath, database.Name, compressParameter, c.compressType), name)
		},
	}, nil
}

// LockDatabase locks a database until UnlockDatabase. If this process ends, or
// the agent can't reach it any more, the agent unlocks the database.
func (c *Client) LockDatabase(ctx context.Context, database string) error {
	return c.hold(ctx, lockKey{c.stanza, database}, onDatabase(lockPath, database), nil, nil)
}

// UnlockDatabase unlocks a database, also one that a killed command left
// locked. If it fails, the agent tries again.
func (c *Client) UnlockDatabase(ctx context.Context, database string) error {
	err := c.post(ctx, onDatabase(unlockPath, database))
	c.release(lockKey{c.stanza, database})
	return err
}

// hold sends a request that stays open after its answer until release, or the
// end of this process. ctx is only for the wait of the answer.
func (c *Client) hold(ctx context.Context, key any, path string, body io.Reader, answer any) error {
	heldCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	response, err := c.do(heldCtx, http.MethodPost, path, body)
	if err != nil {
		stop()
		cancel()
		return err
	}
	end := func() {
		cancel()
		_ = response.Body.Close() // the answer has been read
	}
	if answer != nil {
		err = json.NewDecoder(io.LimitReader(response.Body, maxFailure)).Decode(answer)
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		end()
		return c.wrap(fmt.Errorf("read its answer: %w", err))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[key] = end
	return nil
}

// release ends the request that hold keeps open for a key, if there is one.
func (c *Client) release(key any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if end, ok := c.held[key]; ok {
		end()
		delete(c.held, key)
	}
}

// call sends a request and reads its answer. It waits as long as the agent is
// there: the server may rightly take long.
func (c *Client) call(ctx context.Context, method, path string, answer any) error {
	return c.callWith(ctx, method, path, nil, answer)
}

func (c *Client) callWith(ctx context.Context, method, path string, body io.Reader, answer any) (err error) {
	response, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, response.Body.Close()) }()
	if err := json.NewDecoder(io.LimitReader(response.Body, maxAnswer)).Decode(answer); err != nil {
		return c.wrap(fmt.Errorf("read its answer: %w", err))
	}
	return nil
}

// mayBeRefused tells whether an error may be that the agent refused the
// certificate of this side. With TLS 1.3 the connection is open by then, so the
// error is often only that it was closed.
func mayBeRefused(err error) bool {
	var noAnswer *url.Error // what http.Client returns; an answer has other errors
	var network *net.OpError
	var theirs *tls.CertificateVerificationError // of the agent, that this side refuses
	switch {
	case !errors.As(err, &noAnswer), noAnswer.Timeout(), errors.Is(err, context.Canceled), errors.As(err, &theirs):
		return false
	case errors.As(err, &network) && network.Op == "dial":
		return false
	}
	return true
}

// do sends a request, and returns its answer if it is a success. The caller
// must close its body.
func (c *Client) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, "https://"+c.address+path, body) //nolint:gosec // the address is a setting
	if err != nil {
		return nil, c.wrap(err)
	}
	request.Header.Set(protocolHeader, protocol)
	request.Header.Set(stanzaHeader, c.stanza)
	request.Header.Set(keyHeader, keyScheme+base64.StdEncoding.EncodeToString([]byte(c.key)))
	if u, ok := body.(*upload); ok {
		request.Trailer = u.trailer
	}
	response, err := c.http.Do(request) //nolint:gosec // the address is a setting
	if err != nil {
		return nil, c.wrap(err)
	}
	if err := checkAnswer(response); err != nil {
		return nil, c.wrap(errors.Join(err, response.Body.Close()))
	}
	return response, nil
}

// errUnknownRequest is the answer of an agent of an earlier version.
var errUnknownRequest = errors.New("it doesn't know this request: use the same version of FBVault on both machines")

// checkAnswer returns the error of an answer that is not a success.
func checkAnswer(response *http.Response) error {
	// First: the rest may mean something else in another version.
	if version := response.Header.Get(protocolHeader); version != protocol {
		return protocolError(version, protocol)
	}
	if response.StatusCode/100 == 2 {
		return nil
	}
	var failed failure
	err := json.NewDecoder(io.LimitReader(response.Body, maxFailure)).Decode(&failed)
	if response.StatusCode == http.StatusNotFound && failed.Error == "" {
		return errUnknownRequest
	}
	if err != nil || failed.Error == "" {
		return fmt.Errorf("it answered %s", response.Status)
	}
	return remoteError{failed}
}

func (c *Client) wrap(err error) error {
	return fmt.Errorf("the agent %s: %w", c.address, err)
}
