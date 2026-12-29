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
	var nothing any
	return c.call(ctx, http.MethodPost, spoolPath, &nothing)
}

// History returns the runs of nbackup that Firebird recorded in a database.
func (c *Client) History(ctx context.Context, database string) (history []firebird.HistoryEntry, err error) {
	query := url.Values{databaseParameter: {database}}
	err = c.call(ctx, http.MethodGet, historyPath+"?"+query.Encode(), &history)
	return history, err
}

// call sends a request and reads its answer. It waits as long as the agent is
// there: the server may rightly take long.
func (c *Client) call(ctx context.Context, method, path string, answer any) (err error) {
	response, err := c.do(ctx, method, path, nil)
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
	response, err := c.http.Do(request) //nolint:gosec // the address is a setting
	if err != nil {
		return nil, c.wrap(err)
	}
	if err := checkAnswer(response); err != nil {
		return nil, c.wrap(errors.Join(err, response.Body.Close()))
	}
	return response, nil
}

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
	if err != nil || failed.Error == "" {
		return fmt.Errorf("it answered %s", response.Status)
	}
	return errors.New(failed.Error)
}

func (c *Client) wrap(err error) error {
	return fmt.Errorf("the agent %s: %w", c.address, err)
}
