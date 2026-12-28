package storage

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestWriteErrors(t *testing.T) {
	_, err := Write(t.Context(), t.TempDir(), "a", "rar", strings.NewReader(""))
	require.ErrorContains(t, err, "rar")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Write(ctx, t.TempDir(), "a", Zstd, strings.NewReader("data"))
	assert.ErrorIs(t, err, context.Canceled)
}
