// Package storage stores compressed files, with their checksum, in a local
// folder.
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

// The ways to compress a file, as the setting compress-type has them.
const (
	Zstd = "zst"
	Gzip = "gz"
	None = "none"
)

// File describes a stored file.
type File struct {
	Name         string `json:"file"`          // with the extension of its compression
	CompressType string `json:"compress-type"` // Zstd, Gzip or None
	Size         int64  `json:"size"`          // before compression
	StoredSize   int64  `json:"stored-size"`
	SHA256       string `json:"sha256"` // of the stored file
}

// Digest describes the data that Compress wrote.
type Digest struct {
	Size       int64  `json:"size"` // before compression
	StoredSize int64  `json:"stored-size"`
	SHA256     string `json:"sha256"` // after compression
}

// Compressed is data that another machine has compressed already.
type Compressed interface {
	io.Reader
	// Digest returns what that machine wrote, or why it could not write all of
	// it. It is known only when Read has returned io.EOF.
	Digest() (Digest, error)
}

// ErrTransfer means that data arrived from another machine, but not as it was
// sent.
var ErrTransfer = errors.New("the data is not as it was sent")

// Compress writes src to dst, compressed. When it returns, also with an error,
// it doesn't use dst any more.
func Compress(ctx context.Context, dst io.Writer, compressType string, src io.Reader) (Digest, error) {
	sum := sha256.New()
	count := &counter{}
	compressor, err := newCompressor(compressType, io.MultiWriter(dst, sum, count))
	if err != nil {
		return Digest{}, err
	}
	// Without its ReadFrom: after an error of src, zstd would not wait in Close
	// for the goroutines that still write to dst.
	size, err := io.Copy(struct{ io.Writer }{compressor}, contextReader{ctx, src})
	// Close it after an error too: it ends the goroutines of zstd.
	if err := errors.Join(err, compressor.Close()); err != nil {
		return Digest{}, err
	}
	return Digest{Size: size, StoredSize: count.n, SHA256: hex.EncodeToString(sum.Sum(nil))}, nil
}

// receive writes src to dst as it is, and checks it.
func receive(ctx context.Context, dst io.Writer, src Compressed) (Digest, error) {
	got, err := Compress(ctx, dst, None, src)
	if err != nil {
		return Digest{}, err
	}
	sent, err := src.Digest()
	if err != nil {
		return Digest{}, err
	}
	if got.StoredSize != sent.StoredSize || got.SHA256 != sent.SHA256 {
		return Digest{}, ErrTransfer
	}
	return sent, nil
}

// Write stores src in a new file of folder, called name and the extension of
// the compression. If src is Compressed, it must be so with compressType, and
// is stored as it is. When Write returns without an error, the data is on the
// disk.
func Write(ctx context.Context, folder, name, compressType string, src io.Reader) (_ File, err error) {
	stored := File{Name: name, CompressType: compressType}
	if compressType != None {
		stored.Name += "." + compressType
	}
	path := filepath.Join(folder, stored.Name)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640) //nolint:gosec // in the repository
	if err != nil {
		return File{}, fmt.Errorf("create a file: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", path, closeErr)
		}
	}()

	var digest Digest
	if compressed, ok := src.(Compressed); ok {
		digest, err = receive(ctx, file, compressed)
	} else {
		digest, err = Compress(ctx, file, compressType, src)
	}
	if err != nil {
		return File{}, fmt.Errorf("write %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		return File{}, fmt.Errorf("write %s: %w", path, err)
	}
	stored.Size, stored.StoredSize, stored.SHA256 = digest.Size, digest.StoredSize, digest.SHA256
	return stored, nil
}

func newCompressor(compressType string, w io.Writer) (io.WriteCloser, error) {
	switch compressType {
	case Zstd:
		encoder, err := zstd.NewWriter(w)
		if err != nil {
			return nil, fmt.Errorf("compress with zstd: %w", err)
		}
		return encoder, nil
	case Gzip:
		return gzip.NewWriter(w), nil
	case None:
		return nopCloser{w}, nil
	default:
		return nil, fmt.Errorf("unknown compression %q", compressType)
	}
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

type counter struct{ n int64 }

func (c *counter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// contextReader stops reading when its context is done. It lives only as long
// as the call that has the context.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// SyncFolder writes the entries of a folder to the disk, so a file created or
// renamed there survives a crash of the system.
func SyncFolder(folder string) error {
	f, err := os.Open(folder) //nolint:gosec // in the repository
	if err != nil {
		return fmt.Errorf("sync a folder: %w", err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("sync a folder: %w", err)
	}
	return nil
}
