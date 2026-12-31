package storage

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

// ErrChecksum means that a stored file is not as it was written.
var ErrChecksum = errors.New("the checksum doesn't match: the file is damaged")

// Read writes the data of a stored file of folder to dst, uncompressed. It
// checks the file as it reads it, so what it wrote is good only if it returns
// no error.
func Read(ctx context.Context, folder string, stored File, dst io.Writer) (err error) {
	path := filepath.Join(folder, stored.Name)
	file, err := os.Open(path) //nolint:gosec // in the repository
	if err != nil {
		return fmt.Errorf("open a stored file: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	if err := Decode(ctx, file, stored, dst); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

// Decode is Read for the data of a stored file, src.
func Decode(ctx context.Context, src io.Reader, stored File, dst io.Writer) error {
	sum := sha256.New()
	all := io.TeeReader(contextReader{ctx, src}, sum)
	size, copyErr := decompress(dst, all, stored.CompressType)
	if copyErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	// Read what the decompressor left, for the checksum: a damaged file can end
	// early, and a wrong checksum tells more than an error of the decompressor.
	if _, err := io.Copy(io.Discard, all); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != stored.SHA256 {
		return ErrChecksum
	}
	if copyErr != nil {
		return copyErr
	}
	if size != stored.Size {
		return fmt.Errorf("it has %d bytes of data instead of %d", size, stored.Size)
	}
	return nil
}

// Decompress writes src to dst, uncompressed. src must be compressed with
// compressType. What it wrote is good only if it returns no error.
func Decompress(ctx context.Context, dst io.Writer, compressType string, src Compressed) error {
	sum, count := sha256.New(), &counter{}
	all := io.TeeReader(contextReader{ctx, src}, io.MultiWriter(sum, count))
	to := &recorder{w: dst}
	size, copyErr := decompress(to, all, compressType)
	if to.err != nil {
		return to.err // the rest of src doesn't matter
	}
	// As in Read: the other side may know more than the decompressor.
	if _, err := io.Copy(io.Discard, all); err != nil {
		return fmt.Errorf("receive the data: %w", err)
	}
	sent, err := src.Digest()
	switch {
	case err != nil:
		return err
	case sent.StoredSize != count.n, sent.SHA256 != hex.EncodeToString(sum.Sum(nil)):
		return ErrTransfer
	case copyErr != nil:
		return copyErr
	case sent.Size != size:
		return ErrTransfer
	}
	return nil
}

// recorder keeps the error of a writer.
type recorder struct {
	w   io.Writer
	err error
}

func (r *recorder) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil {
		r.err = err
	}
	return n, err //nolint:wrapcheck // Decompress returns it
}

// decompress returns when nothing reads src any more.
func decompress(dst io.Writer, src io.Reader, compressType string) (int64, error) {
	switch compressType {
	case Zstd:
		decoder, err := zstd.NewReader(src)
		if err != nil {
			return 0, fmt.Errorf("decompress with zstd: %w", err)
		}
		defer decoder.Close()
		return io.Copy(dst, decoder)
	case Gzip:
		decoder, err := gzip.NewReader(src)
		if err != nil {
			return 0, fmt.Errorf("decompress with gzip: %w", err)
		}
		return io.Copy(dst, decoder) //nolint:gosec // the size is that of the database
	case None:
		return io.Copy(dst, src)
	default:
		return 0, fmt.Errorf("unknown compression %q", compressType)
	}
}
