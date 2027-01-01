package repo

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/storage"
)

func TestDecodeFromLostConnection(t *testing.T) {
	lost := fmt.Errorf("the connection is lost: %w", io.EOF)
	body := io.NopCloser(io.MultiReader(strings.NewReader("a part"), iotest.ErrReader(lost)))
	err := decodeFrom(t.Context(), body, nil, storage.File{CompressType: storage.None, Size: 100, StoredSize: 100}, "file", io.Discard)
	require.ErrorIs(t, err, ErrUnreadable, "it is not damaged")
	err = decodeFrom(t.Context(), io.NopCloser(strings.NewReader("a part")), nil, storage.File{CompressType: storage.None, Size: 100, StoredSize: 100}, "file", io.Discard)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUnreadable)
}
