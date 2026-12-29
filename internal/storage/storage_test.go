package storage

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrite(t *testing.T) {
	data := strings.Repeat("firebird ", 10000)
	tests := []struct {
		compressType, name string
		open               func(io.Reader) (io.Reader, error)
	}{
		{Zstd, "database.nbk.zst", func(r io.Reader) (io.Reader, error) { return zstd.NewReader(r) }},
		{Gzip, "database.nbk.gz", func(r io.Reader) (io.Reader, error) { return gzip.NewReader(r) }},
		{None, "database.nbk", func(r io.Reader) (io.Reader, error) { return r, nil }},
	}
	for _, tt := range tests {
		t.Run(tt.compressType, func(t *testing.T) {
			folder := t.TempDir()
			got, err := Write(t.Context(), folder, "database.nbk", tt.compressType, strings.NewReader(data))
			require.NoError(t, err)

			content, err := os.ReadFile(filepath.Join(folder, tt.name))
			require.NoError(t, err)
			sum := sha256.Sum256(content)
			assert.Equal(t, File{
				Name: tt.name, CompressType: tt.compressType, Size: int64(len(data)),
				StoredSize: int64(len(content)), SHA256: hex.EncodeToString(sum[:]),
			}, got)
			r, err := tt.open(bytes.NewReader(content))
			require.NoError(t, err)
			back, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, data, string(back))

			_, err = Write(t.Context(), folder, "database.nbk", tt.compressType, strings.NewReader(data))
			assert.ErrorIs(t, err, os.ErrExist)
		})
	}
}

// sent is data that another machine compressed.
type sent struct {
	io.Reader
	digest Digest
	err    error
}

func (s sent) Digest() (Digest, error) { return s.digest, s.err }

func TestWriteCompressed(t *testing.T) {
	data := strings.Repeat("firebird ", 10000)
	var compressed bytes.Buffer
	digest, err := Compress(t.Context(), &compressed, Zstd, strings.NewReader(data))
	require.NoError(t, err)
	folder := t.TempDir()
	got, err := Write(t.Context(), folder, "a", Zstd, sent{bytes.NewReader(compressed.Bytes()), digest, nil})
	require.NoError(t, err)
	assert.Equal(t, int64(len(data)), got.Size)
	assert.Equal(t, int64(compressed.Len()), got.StoredSize)
	var back bytes.Buffer
	require.NoError(t, Read(t.Context(), folder, got, &back))
	assert.Equal(t, data, back.String())

	changed := bytes.Clone(compressed.Bytes())
	changed[len(changed)/2] ^= 1
	_, err = Write(t.Context(), t.TempDir(), "a", Zstd, sent{bytes.NewReader(changed), digest, nil})
	require.ErrorIs(t, err, ErrTransfer)
	_, err = Write(t.Context(), t.TempDir(), "a", Zstd, sent{bytes.NewReader(changed[:10]), digest, nil})
	require.ErrorIs(t, err, ErrTransfer)
	_, err = Write(t.Context(), t.TempDir(), "a", Zstd, sent{bytes.NewReader(changed), Digest{}, io.ErrClosedPipe})
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestWriteErrors(t *testing.T) {
	_, err := Write(t.Context(), t.TempDir(), "a", "rar", strings.NewReader(""))
	require.ErrorContains(t, err, "rar")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Write(ctx, t.TempDir(), "a", Zstd, strings.NewReader("data"))
	assert.ErrorIs(t, err, context.Canceled)
}

// lateWriter fails the test if it is used after the end.
type lateWriter struct {
	t     *testing.T
	ended atomic.Bool
}

func (l *lateWriter) Write(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	assert.False(l.t, l.ended.Load(), "written after the end")
	return len(p), nil
}

func TestCompressEndsWithItsWriter(t *testing.T) {
	data := make([]byte, 20<<20)
	_, err := rand.Read(data)
	require.NoError(t, err)
	for _, compressType := range []string{Zstd, Gzip, None} {
		w := &lateWriter{t: t}
		_, err := Compress(t.Context(), w, compressType, io.MultiReader(bytes.NewReader(data), iotest.ErrReader(io.ErrClosedPipe)))
		w.ended.Store(true)
		require.ErrorIs(t, err, io.ErrClosedPipe)
	}
	time.Sleep(100 * time.Millisecond)
}
