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
	"hash"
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

// Compressor compresses what is written to it.
type Compressor struct {
	compressor io.WriteCloser
	sum        hash.Hash
	size       int64
	stored     counter
}

// NewCompressor returns a Compressor that writes to dst. The caller must close
// it, also after an error.
func NewCompressor(dst io.Writer, compressType string) (*Compressor, error) {
	c := &Compressor{sum: sha256.New()}
	compressor, err := newCompressor(compressType, io.MultiWriter(dst, c.sum, &c.stored))
	if err != nil {
		return nil, err
	}
	c.compressor = compressor
	return c, nil
}

// Write compresses data. It hides the ReadFrom of zstd: after an error of its
// source, zstd would not wait in Close for the goroutines that still write.
func (c *Compressor) Write(p []byte) (int, error) {
	n, err := c.compressor.Write(p)
	c.size += int64(n)
	return n, err //nolint:wrapcheck // the callers do it
}

// Close writes the end of the data. After it, nothing uses dst any more.
func (c *Compressor) Close() (Digest, error) {
	if err := c.compressor.Close(); err != nil {
		return Digest{}, fmt.Errorf("compress: %w", err)
	}
	return Digest{Size: c.size, StoredSize: c.stored.n, SHA256: hex.EncodeToString(c.sum.Sum(nil))}, nil
}

// Compress writes src to dst, compressed. When it returns, also with an error,
// it doesn't use dst any more.
func Compress(ctx context.Context, dst io.Writer, compressType string, src io.Reader) (Digest, error) {
	compressor, err := NewCompressor(dst, compressType)
	if err != nil {
		return Digest{}, err
	}
	_, err = io.Copy(compressor, contextReader{ctx, src})
	digest, closeErr := compressor.Close()
	if err != nil {
		return Digest{}, err
	}
	return digest, closeErr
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

// FileName returns the name of a file with the extension of its compression.
func FileName(name, compressType string) string {
	if compressType == None {
		return name
	}
	return name + "." + compressType
}

// Encode writes src to dst, compressed. If src is Compressed, it must be so with
// compressType, and Encode checks it and writes it as it is. When it returns, it
// doesn't use dst any more.
func Encode(ctx context.Context, dst io.Writer, compressType string, src io.Reader) (Digest, error) {
	if compressed, ok := src.(Compressed); ok {
		return receive(ctx, dst, compressed)
	}
	return Compress(ctx, dst, compressType, src)
}

// Write stores src in a new file of folder, called name and the extension of
// the compression. If src is Compressed, it must be so with compressType, and
// is stored as it is. When Write returns without an error, the data is on the
// disk.
func Write(ctx context.Context, folder, name, compressType string, src io.Reader) (_ File, err error) {
	stored := File{Name: FileName(name, compressType), CompressType: compressType}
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

	digest, err := Encode(ctx, file, compressType, src)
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
