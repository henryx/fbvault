// Package s3 is a client of Amazon S3, and of the servers compatible with it,
// with the few requests that a repository needs.
package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	connectTimeout = 30 * time.Second
	// silence is how long a connection may stay without sending or receiving.
	silence = 2 * time.Minute

	attempts   = 4                      // of a request
	firstPause = 500 * time.Millisecond // before the second attempt; it then doubles

	maxAnswer = 64 * 1024 * 1024 // of an answer that is not an object
)

// The ways to name the bucket in a URL.
const (
	HostStyle = "host" // bucket.endpoint/key
	PathStyle = "path" // endpoint/bucket/key
)

// Config is what a Client needs.
type Config struct {
	Endpoint  string // a URL without a path; empty: that of Amazon S3 for the region
	Region    string
	Bucket    string
	Style     string // HostStyle or PathStyle
	Key       string
	Secret    string
	CAFile    string // empty: the CAs of the system
	VerifyTLS bool   // whether to check the certificate of the server
}

// Client uses a bucket. It is safe for concurrent use.
type Client struct {
	http     *http.Client
	base     url.URL // with the bucket in the host, if the style says so
	basePath string  // the bucket, if the style has it in the path
	cfg      Config
	pause    time.Duration
	partSize func(n int) int
}

// ParseEndpoint checks the URL of a server.
func ParseEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || strings.Trim(u.Path, "/") != "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		// Without the value, which may hold a password by mistake.
		return nil, errors.New("must be https://host[:port] or http://host[:port]")
	}
	return u, nil
}

// New returns a client. It doesn't connect.
func New(cfg Config) (*Client, error) {
	if cfg.Endpoint == "" {
		cfg.Endpoint = "https://s3." + cfg.Region + ".amazonaws.com"
	}
	base, err := ParseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("the S3 endpoint: %w", err)
	}
	security := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: !cfg.VerifyTLS, //nolint:gosec // a setting, and the command warns
	}
	if cfg.CAFile != "" {
		data, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read the CA of the S3 server: %w", err)
		}
		security.RootCAs = x509.NewCertPool()
		if !security.RootCAs.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("read the CA of the S3 server: %s has no certificate in PEM format", cfg.CAFile)
		}
	}
	c := &Client{cfg: cfg, pause: firstPause, partSize: partSize, base: url.URL{Scheme: base.Scheme, Host: base.Host}}
	if cfg.Style == PathStyle {
		c.basePath = "/" + cfg.Bucket
	} else {
		c.base.Host = cfg.Bucket + "." + base.Host
	}
	dialer := &net.Dialer{Timeout: connectTimeout}
	c.http = &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := dialer.DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return newSilentConn(conn), nil
			},
			TLSHandshakeTimeout: connectTimeout,
			TLSClientConfig:     security,
			IdleConnTimeout:     silence / 2,
			DisableCompression:  true, // the objects must arrive as they are
		},
		// The signature is only for this URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// maxWrite is how much a silentConn writes at a time: a limit holds for a whole
// write, however large.
const maxWrite = 64 * 1024

// silentConn fails when nothing goes through it for too long, in either
// direction: while a request is sent, the transport waits for the answer.
type silentConn struct {
	net.Conn
	written atomic.Pointer[time.Time] // when data was last written; nil: never
}

func newSilentConn(conn net.Conn) *silentConn { return &silentConn{Conn: conn} }

func (c *silentConn) Read(p []byte) (int, error) {
	deadline := time.Now().Add(silence)
	for {
		if err := c.SetReadDeadline(deadline); err != nil {
			return 0, err
		}
		n, err := c.Conn.Read(p)
		if n > 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		written := c.written.Load()
		if written == nil || !written.Add(silence).After(deadline) {
			return n, err
		}
		deadline = written.Add(silence)
	}
}

func (c *silentConn) Write(p []byte) (written int, err error) {
	for {
		if err := c.SetWriteDeadline(time.Now().Add(silence)); err != nil {
			return written, err
		}
		n, err := c.Conn.Write(p[written:min(written+maxWrite, len(p))])
		written += n
		if n > 0 {
			now := time.Now()
			c.written.Store(&now)
		}
		if err != nil || written == len(p) {
			return written, err
		}
	}
}

// Error is an answer of the server that is not a success.
type Error struct {
	Status  int
	Code    string // such as AccessDenied; empty if the answer has none
	Message string
}

func (e *Error) Error() string {
	text := strconv.Itoa(e.Status) + " " + http.StatusText(e.Status)
	if e.Code != "" {
		text = e.Code
	}
	if e.Message != "" {
		text += ": " + e.Message
	}
	return text
}

// ErrChanged means that the condition of a request is false: the object is not
// the expected one.
var ErrChanged = errors.New("the object has changed")

// Is lets errors.Is find fs.ErrNotExist, for an object that is not there, and
// ErrChanged.
func (e *Error) Is(target error) bool {
	switch target {
	case fs.ErrNotExist:
		return e.Status == http.StatusNotFound && e.Code != "NoSuchBucket"
	case ErrChanged:
		return e.Status == http.StatusPreconditionFailed || e.Status == http.StatusConflict
	default:
		return false
	}
}

// Condition is what must be true of an object for a request to change it.
type Condition struct {
	Missing bool   // there is none
	ETag    string // it has this one; empty: any
}

func (c Condition) headers() http.Header {
	h := http.Header{}
	if c.Missing {
		h.Set("If-None-Match", "*")
	}
	if c.ETag != "" {
		h.Set("If-Match", c.ETag)
	}
	return h
}

// URL returns the name of an object as other tools have it.
func (c *Client) URL(key string) string { return "s3://" + c.cfg.Bucket + "/" + key }

// request is a request to the server, which send may repeat.
type request struct {
	method string
	key    string // empty: the bucket
	query  url.Values
	header http.Header
	body   []byte
}

// send sends a request, and returns the answer if it is a success. It tries
// again after the errors that may pass. The caller must close the body.
func (c *Client) send(ctx context.Context, r request) (*http.Response, error) {
	pause := c.pause
	for attempt := 1; ; attempt++ {
		response, err := c.sendOnce(ctx, r)
		if err == nil || attempt == attempts || ctx.Err() != nil || !mayPass(err) {
			if err != nil && ctx.Err() != nil {
				err = ctx.Err()
			}
			return response, c.wrap(err)
		}
		select {
		case <-ctx.Done():
			return nil, c.wrap(ctx.Err())
		case <-time.After(pause):
		}
		pause *= 2
	}
}

func (c *Client) wrap(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("the S3 bucket %s at %s: %w", c.cfg.Bucket, c.base.Host, err)
}

func mayPass(err error) bool {
	var answer *Error
	if errors.As(err, &answer) {
		switch answer.Status {
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests:
			return true
		}
		return false
	}
	var certificate *tls.CertificateVerificationError
	return !errors.As(err, &certificate)
}

func (c *Client) sendOnce(ctx context.Context, r request) (*http.Response, error) {
	request, err := c.newRequest(ctx, r, time.Now())
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request) //nolint:gosec // the address is a setting
	if err != nil {
		var where *url.Error // the URL adds nothing
		if errors.As(err, &where) {
			err = where.Err
		}
		return nil, err
	}
	if response.StatusCode/100 == 2 {
		return response, nil
	}
	return nil, errors.Join(readError(response), response.Body.Close())
}

func readError(response *http.Response) error {
	e := &Error{Status: response.StatusCode}
	// Without an XML body only the status is known.
	var body struct{ Code, Message string }
	if err := xml.NewDecoder(io.LimitReader(response.Body, maxAnswer)).Decode(&body); err == nil {
		e.Code, e.Message = body.Code, body.Message
	}
	if response.StatusCode/100 == 3 && e.Message == "" {
		e.Message = "the bucket is elsewhere: check its region and endpoint"
	}
	return e
}

// newRequest returns a signed request.
func (c *Client) newRequest(ctx context.Context, r request, now time.Time) (*http.Request, error) {
	u := c.base
	u.Path = c.basePath + "/" + r.key
	u.RawPath = escape(u.Path, true)
	u.RawQuery = canonicalQuery(r.query)
	request, err := http.NewRequestWithContext(ctx, r.method, u.String(), bytes.NewReader(r.body))
	if err != nil {
		return nil, fmt.Errorf("make the request: %w", err)
	}
	for name, values := range r.header {
		request.Header[name] = values
	}
	c.sign(request, r.body, now)
	return request, nil
}

// discard reads and closes an answer that has nothing of interest.
func (c *Client) discard(response *http.Response) error {
	_, err := io.Copy(io.Discard, io.LimitReader(response.Body, maxAnswer))
	return c.wrap(errors.Join(err, response.Body.Close()))
}

// Object is what an answer tells of an object.
type Object struct {
	ETag string
	// Age is how long ago the object was written, by the clock of the server; it
	// has whole seconds.
	Age time.Duration
}

func objectOf(response *http.Response) Object {
	o := Object{ETag: response.Header.Get("ETag")}
	now, err := http.ParseTime(response.Header.Get("Date"))
	written, writtenErr := http.ParseTime(response.Header.Get("Last-Modified"))
	if err == nil && writtenErr == nil {
		o.Age = now.Sub(written)
	}
	return o
}

// Put writes a small object, if a condition is true.
func (c *Client) Put(ctx context.Context, key string, data []byte, condition Condition) (etag string, err error) {
	response, err := c.send(ctx, request{method: http.MethodPut, key: key, body: data, header: condition.headers()})
	if err != nil {
		return "", err
	}
	return response.Header.Get("ETag"), c.discard(response)
}

// Open returns the data of an object, which the caller must close.
func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	response, err := c.send(ctx, request{method: http.MethodGet, key: key})
	if err != nil {
		return nil, Object{}, err
	}
	return response.Body, objectOf(response), nil
}

// Get reads a small object.
func (c *Client) Get(ctx context.Context, key string) ([]byte, Object, error) {
	body, object, err := c.Open(ctx, key)
	if err != nil {
		return nil, Object{}, err
	}
	data, err := io.ReadAll(io.LimitReader(body, maxAnswer))
	return data, object, c.wrap(errors.Join(err, body.Close()))
}

// Delete deletes an object, if a condition is true. Without a condition it is
// not an error if there is none.
func (c *Client) Delete(ctx context.Context, key string, condition Condition) error {
	response, err := c.send(ctx, request{method: http.MethodDelete, key: key, header: condition.headers()})
	if err != nil {
		return err
	}
	return c.discard(response)
}

// List returns the objects whose keys start with a prefix, and with a delimiter
// also the folders: the parts of the keys up to the first one after the prefix,
// whose objects it leaves out.
func (c *Client) List(ctx context.Context, prefix, delimiter string) (keys, folders []string, err error) {
	query := url.Values{"list-type": {"2"}, "prefix": {prefix}}
	if delimiter != "" {
		query.Set("delimiter", delimiter)
	}
	for {
		var page struct {
			IsTruncated           bool
			NextContinuationToken string
			Contents              []struct{ Key string }
			CommonPrefixes        []struct{ Prefix string }
		}
		if err := c.sendXML(ctx, request{method: http.MethodGet, query: query}, &page); err != nil {
			return nil, nil, err
		}
		for _, o := range page.Contents {
			keys = append(keys, o.Key)
		}
		for _, p := range page.CommonPrefixes {
			folders = append(folders, p.Prefix)
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return keys, folders, nil
		}
		query.Set("continuation-token", page.NextContinuationToken)
	}
}

// sendXML sends a request and reads its answer. Some requests can fail after
// the status, which is then that of a success.
func (c *Client) sendXML(ctx context.Context, r request, answer any) error {
	response, err := c.send(ctx, r)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err = errors.Join(err, response.Body.Close()); err != nil {
		return c.wrap(err)
	}
	var failed struct {
		XMLName       xml.Name
		Code, Message string
	}
	if err := xml.Unmarshal(data, &failed); err != nil {
		return c.wrap(fmt.Errorf("read its answer: %w", err))
	}
	if failed.XMLName.Local == "Error" {
		return c.wrap(&Error{Status: http.StatusInternalServerError, Code: failed.Code, Message: failed.Message})
	}
	if err := xml.Unmarshal(data, answer); err != nil {
		return c.wrap(fmt.Errorf("read its answer: %w", err))
	}
	return nil
}
