//go:build integration

package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testConfig returns the settings of the server that withservices started.
func testConfig(t *testing.T) Config {
	t.Helper()
	endpoint := os.Getenv("TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("TEST_S3_ENDPOINT is not set")
	}
	return Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: os.Getenv("TEST_S3_BUCKET"), Style: PathStyle,
		Key: os.Getenv("TEST_S3_KEY"), Secret: os.Getenv("TEST_S3_KEY_SECRET"), CAFile: os.Getenv("TEST_S3_CA_FILE"), VerifyTLS: true,
	}
}

func TestObjects(t *testing.T) {
	for _, style := range []string{PathStyle, HostStyle} {
		t.Run(style, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Style = style
			c, err := New(cfg)
			require.NoError(t, err)
			prefix := style + "/%2Fdata à+&/"
			for _, key := range []string{"a", "f/1", "f/2"} {
				_, err := c.Put(t.Context(), prefix+key, []byte(key), Condition{})
				require.NoError(t, err)
			}
			data, o, err := c.Get(t.Context(), prefix+"f/1")
			require.NoError(t, err)
			assert.Equal(t, "f/1", string(data))
			assert.NotEmpty(t, o.ETag)
			assert.Less(t, o.Age, time.Minute)

			keys, folders, err := c.List(t.Context(), prefix, "/")
			require.NoError(t, err)
			assert.Equal(t, []string{prefix + "a"}, keys)
			assert.Equal(t, []string{prefix + "f/"}, folders)
			keys, _, err = c.List(t.Context(), prefix, "")
			require.NoError(t, err)
			assert.Len(t, keys, 3)

			require.NoError(t, c.Delete(t.Context(), prefix+"a", Condition{}))
			require.NoError(t, c.Delete(t.Context(), prefix+"a", Condition{}), "deleted already")
			_, _, err = c.Get(t.Context(), prefix+"a")
			assert.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

// The lock of a stanza needs these.
func TestConditionsOfServer(t *testing.T) {
	c, err := New(testConfig(t))
	require.NoError(t, err)
	ctx := t.Context()
	first, err := c.Put(ctx, "lock", []byte("1"), Condition{Missing: true})
	require.NoError(t, err)
	_, err = c.Put(ctx, "lock", []byte("2"), Condition{Missing: true})
	require.ErrorIs(t, err, ErrChanged)
	second, err := c.Put(ctx, "lock", []byte("2"), Condition{ETag: first})
	require.NoError(t, err)
	_, err = c.Put(ctx, "lock", []byte("3"), Condition{ETag: first})
	require.ErrorIs(t, err, ErrChanged)
	require.ErrorIs(t, c.Delete(ctx, "lock", Condition{ETag: first}), ErrChanged)
	data, _, err := c.Get(ctx, "lock")
	require.NoError(t, err)
	assert.Equal(t, "2", string(data))
	require.NoError(t, c.Delete(ctx, "lock", Condition{ETag: second}))
	_, err = c.Put(ctx, "lock", []byte("4"), Condition{ETag: second})
	require.Error(t, err, "there is none")
}

// A download that goes on after a lost connection needs these.
func TestRangesOfServer(t *testing.T) {
	c, err := New(testConfig(t))
	require.NoError(t, err)
	etag, err := c.Put(t.Context(), "range", []byte("0123456789"), Condition{})
	require.NoError(t, err)
	body, err := c.openRest(t.Context(), "range", etag, 4)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	assert.Equal(t, "456789", string(got))

	_, err = c.Put(t.Context(), "range", []byte("9876543210"), Condition{})
	require.NoError(t, err)
	_, err = c.openRest(t.Context(), "range", etag, 4)
	require.ErrorIs(t, err, ErrChanged)
}

func openUploads(t *testing.T, c *Client) int {
	t.Helper()
	var page struct{ Upload []struct{ Key string } }
	require.NoError(t, c.sendXML(t.Context(), request{method: http.MethodGet, query: url.Values{"uploads": {""}, "prefix": {"up/a"}}}, &page))
	return len(page.Upload)
}

func TestUploadToServer(t *testing.T) {
	c, err := New(testConfig(t))
	require.NoError(t, err)
	c.partSize = func(n int) int { return (5 + n) * mebibyte }
	want := make([]byte, 12*mebibyte)
	_, _ = rand.Read(want)
	for _, size := range []int{0, 100, 5 * mebibyte, len(want)} {
		require.NoError(t, c.Upload(t.Context(), "up/a", bytes.NewReader(want[:size])))
		body, _, err := c.Open(t.Context(), "up/a")
		require.NoError(t, err)
		got, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		assert.True(t, bytes.Equal(want[:size], got), size)
	}

	// Cancelled: the parts go.
	ctx, cancel := context.WithCancel(t.Context())
	src := io.MultiReader(bytes.NewReader(want), iotest.ErrReader(context.Canceled))
	err = c.Upload(ctx, "up/a-cancelled", io.TeeReader(src, writerFunc(func(int) { cancel() })))
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, openUploads(t, c))

	// Killed: another process deletes them.
	var upload struct{ UploadId string } //nolint:revive // the name in the answer
	require.NoError(t, c.sendXML(t.Context(), request{method: http.MethodPost, key: "up/a", query: url.Values{"uploads": {""}}}, &upload))
	require.Equal(t, 1, openUploads(t, c))
	require.NoError(t, c.AbortUploads(t.Context(), "up/a"))
	assert.Zero(t, openUploads(t, c))
}

type writerFunc func(n int)

func (f writerFunc) Write(p []byte) (int, error) { f(len(p)); return len(p), nil }

func TestWrongSettings(t *testing.T) {
	right := testConfig(t)
	tests := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"key", func(c *Config) { c.Key = "nosuch" }, "InvalidAccessKeyId"},
		{"secret", func(c *Config) { c.Secret = "wrong-secret" }, "SignatureDoesNotMatch"},
		{"bucket", func(c *Config) { c.Bucket = "nosuch" }, "NoSuchBucket"},
		{"unknown CA", func(c *Config) { c.CAFile = "" }, "certificate"},
		{"no server", func(c *Config) { c.Endpoint = "https://localhost:1" }, "refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := right
			tt.change(&cfg)
			c, err := New(cfg)
			require.NoError(t, err)
			c.pause = time.Millisecond
			_, _, err = c.List(t.Context(), "", "")
			require.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), cfg.Secret)
		})
	}
	right.CAFile, right.VerifyTLS = "", false
	c, err := New(right)
	require.NoError(t, err)
	_, _, err = c.List(t.Context(), "", "")
	require.NoError(t, err, "without the check of the certificate")
}
