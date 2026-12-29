package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"

	"fbvault/internal/firebird"
	"fbvault/internal/storage"
)

// backup makes a backup with nbackup, and sends it.
func (s *Server) backup(w http.ResponseWriter, r *http.Request) {
	level, err := strconv.ParseUint(r.URL.Query().Get(levelParameter), 10, 16)
	if err != nil {
		s.failRequest(w, r, fmt.Errorf("the level of the backup: %w", err))
		return
	}
	file, err := s.firebird(r).Backup(r.Context(), database(r), int(level))
	if err != nil {
		s.failRequest(w, r, err)
		return
	}
	defer s.close(r, file)
	header, err := file.Header()
	if err != nil {
		s.failRequest(w, r, fmt.Errorf("the backup that the server made: %w", err))
		return
	}
	s.send(w, r, file, &header, nil)
}

// export makes a logical backup, and sends it.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	file, err := s.firebird(r).Export(r.Context(), database(r))
	if err != nil {
		s.failRequest(w, r, err)
		return
	}
	defer s.close(r, file)
	s.send(w, r, file, nil, nil)
}

// close closes a file, and deletes it if it is a backup. The client has it
// already, so an error is only for the log: the next backup deletes the file.
func (s *Server) close(r *http.Request, file firebird.File) {
	if err := file.Close(); err != nil {
		s.logger.Warn("can't close a file", "stanza", r.Header.Get(stanzaHeader), "error", err)
	}
}

// send answers with the data of a file, compressed as the request says. check,
// if there is one, tells at the end whether the data is good.
func (s *Server) send(w http.ResponseWriter, r *http.Request, file io.Reader, header *firebird.BackupHeader, check func() error) {
	compressType := r.URL.Query().Get(compressParameter)
	if !slices.Contains([]string{storage.Zstd, storage.Gzip, storage.None}, compressType) {
		s.failRequest(w, r, fmt.Errorf("unknown compression %q", compressType))
		return
	}
	if header != nil {
		data, err := json.Marshal(header)
		if err != nil {
			s.failRequest(w, r, err)
			return
		}
		w.Header().Set(backupHeader, string(data))
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Trailer", digestTrailer+", "+failureTrailer)
	w.WriteHeader(http.StatusOK)

	digest, err := storage.Compress(r.Context(), w, compressType, file)
	if err == nil && check != nil {
		err = check()
	}
	name, value := digestTrailer, any(digest)
	if err != nil {
		name, value = failureTrailer, newFailure(s.failed(r, fmt.Errorf("send the data: %w", err)))
	}
	data, err := json.Marshal(value)
	if err != nil {
		s.logger.Warn("can't end an answer", "error", err) // the client takes it as not complete
		return
	}
	// A trailer can't have every character.
	w.Header().Set(name, strconv.QuoteToASCII(string(data)))
}

// readTrailer reads a trailer into value.
func readTrailer(trailer string, value any) error {
	data, err := strconv.Unquote(trailer)
	if err == nil {
		err = json.Unmarshal([]byte(data), value)
	}
	if err != nil {
		return fmt.Errorf("read the end of its answer: %w", err)
	}
	return nil
}

// transfer is the data of an answer: a firebird.File and storage.Compressed.
type transfer struct {
	client   *Client
	response *http.Response
	name     string
	header   *firebird.BackupHeader // nil if it is logical
}

func (t *transfer) Name() string { return t.name }

var errNoHeader = errors.New("the agent sent no header of the backup")

func (t *transfer) Header() (firebird.BackupHeader, error) {
	if t.header == nil {
		return firebird.BackupHeader{}, errNoHeader
	}
	return *t.header, nil
}

func (t *transfer) Read(p []byte) (int, error) {
	n, err := t.response.Body.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = t.client.wrap(err)
	}
	return n, err //nolint:wrapcheck // io.EOF must stay so
}

var errIncomplete = errors.New("its answer is not complete")

// Digest implements storage.Compressed.
func (t *transfer) Digest() (storage.Digest, error) {
	if failed := t.response.Trailer.Get(failureTrailer); failed != "" {
		var f failure
		if err := readTrailer(failed, &f); err != nil {
			return storage.Digest{}, t.client.wrap(err)
		}
		return storage.Digest{}, t.client.wrap(remoteError{f})
	}
	digest := t.response.Trailer.Get(digestTrailer)
	if digest == "" {
		return storage.Digest{}, t.client.wrap(errIncomplete)
	}
	var d storage.Digest
	if err := readTrailer(digest, &d); err != nil {
		return storage.Digest{}, t.client.wrap(err)
	}
	return d, nil
}

// Close ends the request, also if the data has not arrived: the agent then stops
// sending it, and deletes the backup.
func (t *transfer) Close() error {
	if err := t.response.Body.Close(); err != nil {
		return t.client.wrap(err)
	}
	return nil
}

// receive sends a request whose answer is data. The data arrives as long as ctx
// is not done.
func (c *Client) receive(ctx context.Context, method, path, name string) (*transfer, error) {
	response, err := c.do(ctx, method, path, nil) //nolint:bodyclose // the caller closes it, with the transfer
	if err != nil {
		return nil, err
	}
	t := &transfer{client: c, response: response, name: name}
	if header := response.Header.Get(backupHeader); header != "" {
		t.header = &firebird.BackupHeader{}
		if err := json.Unmarshal([]byte(header), t.header); err != nil {
			return nil, errors.Join(c.wrap(fmt.Errorf("read the header of the backup: %w", err)), t.Close())
		}
	}
	return t, nil
}
