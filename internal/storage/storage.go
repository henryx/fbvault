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

// Write stores src in a new file of folder, called name and the extension of
// the compression. When it returns without an error, the data is on the disk.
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

	sum := sha256.New()
	count := &counter{}
	compressor, err := newCompressor(compressType, io.MultiWriter(file, sum, count))
	if err != nil {
		return File{}, err
	}
	stored.Size, err = io.Copy(compressor, contextReader{ctx, src})
	// Close it after an error too: it ends the goroutines of zstd.
	if err := errors.Join(err, compressor.Close()); err != nil {
		return File{}, fmt.Errorf("write %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		return File{}, fmt.Errorf("write %s: %w", path, err)
	}
	stored.StoredSize = count.n
	stored.SHA256 = hex.EncodeToString(sum.Sum(nil))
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
