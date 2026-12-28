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

	sum := sha256.New()
	src := io.TeeReader(contextReader{ctx, file}, sum)
	size, copyErr := decompress(dst, src, stored.CompressType)
	if copyErr != nil && ctx.Err() != nil {
		return fmt.Errorf("read %s: %w", path, ctx.Err())
	}
	// Read what the decompressor left, for the checksum: a damaged file can end
	// early, and a wrong checksum tells more than an error of the decompressor.
	if _, err := io.Copy(io.Discard, src); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != stored.SHA256 {
		return fmt.Errorf("read %s: %w", path, ErrChecksum)
	}
	if copyErr != nil {
		return fmt.Errorf("read %s: %w", path, copyErr)
	}
	if size != stored.Size {
		return fmt.Errorf("read %s: it has %d bytes of data instead of %d", path, size, stored.Size)
	}
	return nil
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
