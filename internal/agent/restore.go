package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"fbvault/internal/firebird"
	"fbvault/internal/storage"
)

const maxRestoreRequest = 1024 * 1024

// received are the backups that an agent has received and not deleted yet. It
// is safe for concurrent use.
type received struct {
	mu      sync.Mutex                  // protects backups
	backups map[backupKey]chan struct{} // closed when the backup is deleted
}

type backupKey struct{ stanza, name string }

func (r *received) add(key backupKey) (deleted chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backups == nil {
		r.backups = make(map[backupKey]chan struct{})
	}
	deleted = make(chan struct{})
	r.backups[key] = deleted
	return deleted
}

func (r *received) has(key backupKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.backups[key] != nil
}

// take removes a backup, for the caller to delete it and close the channel. It
// returns nil if there is none.
func (r *received) take(key backupKey) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	deleted := r.backups[key]
	delete(r.backups, key)
	return deleted
}

var (
	errNoRestores = errors.New("it accepts no restore of this stanza: to allow them, set allow-restore = true in its configuration file and restart it")
	errNoBackup   = errors.New("the agent doesn't have this backup any more")
	errNames      = errors.New("wrong number of backups to restore")
)

// ifAllowed lets next answer only for a stanza with allow-restore.
func (s *Server) ifAllowed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name := r.Header.Get(stanzaHeader); !s.cfg.Stanzas[name].AllowRestore {
			s.logger.Warn("refused a restore: the stanza has no allow-restore", "stanza", name, "client", r.RemoteAddr)
			s.fail(w, http.StatusForbidden, errNoRestores)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requestData is the data of a request, a storage.Compressed.
type requestData struct{ request *http.Request }

func (d requestData) Read(p []byte) (int, error) {
	return d.request.Body.Read(p) //nolint:wrapcheck // io.EOF must stay so
}

func (d requestData) Digest() (digest storage.Digest, err error) {
	trailer := d.request.Trailer.Get(digestTrailer)
	if trailer == "" {
		return digest, errIncomplete
	}
	err = readTrailer(trailer, &digest)
	return digest, err
}

// receive stores a backup in the spool folder until another request discards
// it, or this one ends because the client goes away or the agent stops.
func (s *Server) receive(w http.ResponseWriter, r *http.Request) {
	ctx, fb, query := r.Context(), s.firebird(r), r.URL.Query()
	logical, err := strconv.ParseBool(query.Get(logicalParameter))
	if err != nil {
		s.failRequest(w, r, fmt.Errorf("the kind of the backup: %w", err))
		return
	}
	name, err := fb.Receive(ctx, logical, func(dst io.Writer) error {
		return storage.Decompress(ctx, dst, query.Get(compressParameter), requestData{r})
	})
	if err != nil {
		s.failRequest(w, r, err)
		return
	}
	key := backupKey{r.Header.Get(stanzaHeader), name}
	deleted := s.backups.add(key)

	data, err := json.Marshal(name)
	if err == nil {
		_, err = w.Write(data)
	}
	if err = errors.Join(err, http.NewResponseController(w).Flush()); err != nil {
		s.logger.Debug("can't answer", "error", err) // the context is done then
	}
	select {
	case <-deleted:
		return
	case <-ctx.Done():
	}
	if s.backups.take(key) == nil {
		return
	}
	logger := s.logger.With("stanza", key.stanza)
	logger.Warn("deleting a backup from the spool folder, whose restore was interrupted")
	if err := fb.Discard(context.WithoutCancel(ctx), name); err != nil {
		logger.Error("the backup is still in the spool folder: the next backup or restore deletes it", "error", err)
	}
}

// discard deletes a received backup. It is not an error if the agent has just
// deleted it.
func (s *Server) discard(fb Firebird, r *http.Request) (any, error) {
	key := backupKey{r.Header.Get(stanzaHeader), r.URL.Query().Get(nameParameter)}
	deleted := s.backups.take(key)
	if deleted == nil {
		return nil, nil
	}
	defer close(deleted)
	return nil, fb.Discard(context.WithoutCancel(r.Context()), key.name)
}

func (s *Server) receivedHeader(fb Firebird, r *http.Request) (any, error) {
	name := r.URL.Query().Get(nameParameter)
	if !s.backups.has(backupKey{r.Header.Get(stanzaHeader), name}) {
		return nil, errNoBackup
	}
	return fb.Header(r.Context(), name)
}

// restore restores a database, only from backups that the agent has received:
// the client can't choose another file.
func (s *Server) restore(fb Firebird, r *http.Request) (any, error) {
	var request restoreRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRestoreRequest)).Decode(&request); err != nil {
		return nil, fmt.Errorf("read the request: %w", err)
	}
	if len(request.Names) == 0 || request.Logical && len(request.Names) != 1 {
		return nil, errNames
	}
	stanza := r.Header.Get(stanzaHeader)
	for _, name := range request.Names {
		if !s.backups.has(backupKey{stanza, name}) {
			return nil, errNoBackup
		}
	}
	s.logger.Info("restoring a database", "stanza", stanza, "target", request.Database, "client", r.RemoteAddr)
	if request.Logical {
		return nil, fb.Import(r.Context(), request.Database, request.Names[0])
	}
	return nil, fb.Restore(r.Context(), request.Database, request.Names...)
}

// AllowsRestores fails if the agent accepts no restore of the stanza.
func (c *Client) AllowsRestores(ctx context.Context) error {
	var nothing any
	return c.call(ctx, http.MethodGet, allowedPath, &nothing)
}

// FreeSpace returns how many bytes are free in the spool folder of the agent. It
// is not known if the agent can't tell, also because it is of an earlier version.
func (c *Client) FreeSpace(ctx context.Context) (bytes int64, known bool, err error) {
	var free freeSpace
	err = c.call(ctx, http.MethodGet, freeSpacePath, &free)
	if errors.Is(err, errUnknownRequest) {
		return 0, false, nil
	}
	return free.Bytes, free.Known, err
}

// upload is the body of a request with data. The trailer has the digest at the
// end of the data: before, only the HTTP client may use it.
type upload struct {
	*io.PipeReader
	trailer http.Header
	digest  string // set before the end of the pipe
}

func (u *upload) Read(p []byte) (int, error) {
	n, err := u.PipeReader.Read(p)
	if errors.Is(err, io.EOF) {
		u.trailer.Set(digestTrailer, u.digest)
	}
	return n, err //nolint:wrapcheck // io.EOF must stay so
}

// pipeWriter remembers that the other side of a pipe was closed.
type pipeWriter struct {
	*io.PipeWriter
	closed bool
}

func (p *pipeWriter) Write(data []byte) (int, error) {
	n, err := p.PipeWriter.Write(data)
	p.closed = p.closed || err != nil
	return n, err //nolint:wrapcheck // the error of the request replaces it
}

// Receive sends a backup, whose data write writes, to the spool folder of the
// agent, and returns its name there. The agent deletes it when Discard says so,
// or if this process ends or the agent can't reach it any more.
func (c *Client) Receive(ctx context.Context, logical bool, write func(io.Writer) error) (string, error) {
	reader, pipe := io.Pipe()
	body := &upload{PipeReader: reader, trailer: http.Header{digestTrailer: nil}}
	writer := &pipeWriter{PipeWriter: pipe}
	written := make(chan error, 1)
	// It ends when write does: at the latest, when the pipe is closed below.
	go func() {
		var err error
		body.digest, err = c.compress(writer, write)
		_ = pipe.CloseWithError(err) // it returns no error
		written <- err
	}()

	query := url.Values{logicalParameter: {strconv.FormatBool(logical)}, compressParameter: {c.compressType}}
	var name string
	key := new(int) // the name is not known yet
	err := c.hold(ctx, key, receivePath+"?"+query.Encode(), body, &name)
	_ = reader.Close() // it returns no error
	if writeErr := <-written; writeErr != nil && !writer.closed {
		c.release(key)
		return "", writeErr // the request failed because of it
	}
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[backupKey{c.stanza, name}] = c.held[key]
	delete(c.held, key)
	return name, nil
}

// compress compresses what write writes, and returns the value of the trailer.
func (c *Client) compress(dst io.Writer, write func(io.Writer) error) (string, error) {
	compressor, err := storage.NewCompressor(dst, c.compressType)
	if err != nil {
		return "", err
	}
	err = write(compressor)
	digest, closeErr := compressor.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	data, err := json.Marshal(digest)
	if err != nil {
		return "", fmt.Errorf("describe the data: %w", err)
	}
	return strconv.QuoteToASCII(string(data)), nil
}

func onBackup(path, name string) string {
	return path + "?" + url.Values{nameParameter: {name}}.Encode()
}

// Header reads the header of a backup that Receive sent, unless it is logical.
func (c *Client) Header(ctx context.Context, name string) (h firebird.BackupHeader, err error) {
	err = c.call(ctx, http.MethodGet, onBackup(receivedHeaderPath, name), &h)
	return h, err
}

// Restore restores a database from a chain of backups that Receive sent, the
// full one first.
func (c *Client) Restore(ctx context.Context, database string, names ...string) error {
	return c.restore(ctx, restoreRequest{Database: database, Names: names})
}

// Import restores a database from a logical backup that Receive sent.
func (c *Client) Import(ctx context.Context, database, name string) error {
	return c.restore(ctx, restoreRequest{Database: database, Names: []string{name}, Logical: true})
}

func (c *Client) restore(ctx context.Context, request restoreRequest) error {
	data, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("describe the restore: %w", err)
	}
	var nothing any
	return c.callWith(ctx, http.MethodPost, restorePath, bytes.NewReader(data), &nothing)
}

// Discard deletes a backup that Receive sent. If the agent doesn't answer, it
// deletes the backup by itself, so Discard asks it only once: a chain may be
// long, and each request takes time to fail.
func (c *Client) Discard(ctx context.Context, name string) error {
	defer c.release(backupKey{c.stanza, name})
	if c.isLost() {
		return nil
	}
	err := c.post(ctx, onBackup(discardPath, name))
	var answered remoteError
	if err != nil && !errors.As(err, &answered) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lost = true
	}
	return err
}

func (c *Client) isLost() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lost
}
