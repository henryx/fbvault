package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"fbvault/internal/storage"
)

// ErrUnreadable means that the data of a backup could not be read, for a reason
// that tells nothing of the backup: the connection was lost, or the S3 server
// refused.
var ErrUnreadable = errors.New("the data can't be read from the repository")

var errUploadEnded = errors.New("the upload has ended")

// encodeTo compresses the data of a backup while upload sends it, and returns
// the file that it is stored in, name or that with an extension.
func encodeTo(ctx context.Context, name, compressType string, src io.Reader, upload func(name string, data io.Reader) error) (storage.File, error) {
	name = storage.FileName(name, compressType)
	reader, writer := io.Pipe()
	var digest storage.Digest
	var encodeErr error
	encoded := make(chan struct{})
	// It ends when src does, or when the reader is closed below.
	go func() {
		defer close(encoded)
		digest, encodeErr = storage.Encode(ctx, writer, compressType, src)
		_ = writer.CloseWithError(encodeErr) // it returns no error
	}()
	err := upload(name, reader)
	_ = reader.CloseWithError(errUploadEnded) // it returns no error
	<-encoded
	if encodeErr != nil && !errors.Is(encodeErr, errUploadEnded) {
		return storage.File{}, encodeErr // the upload failed because of it
	}
	if err != nil {
		return storage.File{}, err
	}
	return storage.File{Name: name, CompressType: compressType, Size: digest.Size, StoredSize: digest.StoredSize, SHA256: digest.SHA256}, nil
}

// decodeFrom writes to dst the data of a stored file, and checks it. body and
// openErr are the results of the request for the file, and location its name.
func decodeFrom(ctx context.Context, body io.ReadCloser, openErr error, stored storage.File, location string, dst io.Writer) (err error) {
	if errors.Is(openErr, fs.ErrNotExist) {
		return fmt.Errorf("open a stored file: %w", openErr)
	}
	if openErr != nil {
		return fmt.Errorf("open a stored file: %w: %w", ErrUnreadable, openErr)
	}
	defer func() { err = errors.Join(err, body.Close()) }()
	src := &failureReader{r: body}
	err = storage.Decode(ctx, src, stored, dst)
	if src.err != nil {
		// Whatever Decode says of the part that arrived.
		err = fmt.Errorf("%w: %w", ErrUnreadable, src.err)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", location, err)
	}
	return nil
}

// failureReader keeps the error of a reader, unless it is io.EOF.
type failureReader struct {
	r   io.Reader
	err error
}

func (f *failureReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	// Not errors.Is: an error that wraps io.EOF is that of a lost connection.
	if err != nil && err != io.EOF { //nolint:errorlint // see above
		f.err = err
	}
	return n, err //nolint:wrapcheck // io.EOF must stay so
}
