package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestRead(t *testing.T) {
	data := make([]byte, 1<<20)
	_, _ = rand.Read(data) // it never fails
	for _, compressType := range []string{Zstd, Gzip, None} {
		t.Run(compressType, func(t *testing.T) {
			folder := t.TempDir()
			stored, err := Write(t.Context(), folder, "a", compressType, bytes.NewReader(data))
			require.NoError(t, err)
			var got bytes.Buffer
			require.NoError(t, Read(t.Context(), folder, stored, &got))
			assert.True(t, bytes.Equal(data, got.Bytes()))

			require.ErrorContains(t, Read(t.Context(), folder, stored, brokenWriter{}), "disk full")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, Read(ctx, folder, stored, &got), context.Canceled)
			wrongSize := stored
			wrongSize.Size++
			require.Error(t, Read(t.Context(), folder, wrongSize, &got))

			path := filepath.Join(folder, stored.Name)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			for name, damaged := range map[string][]byte{
				"start":   append([]byte{content[0] ^ 0xff}, content[1:]...),
				"middle":  append(append(bytes.Clone(content[:5000]), content[5000]^0xff), content[5001:]...),
				"cut":     content[:len(content)/2],
				"longer":  append(bytes.Clone(content), 0),
				"emptied": nil,
			} {
				require.NoError(t, os.WriteFile(path, damaged, 0o600))
				require.ErrorIs(t, Read(t.Context(), folder, stored, &got), ErrChecksum, name)
			}
			require.NoError(t, os.Remove(path))
			require.ErrorIs(t, Read(t.Context(), folder, stored, &got), os.ErrNotExist)
		})
	}
}
