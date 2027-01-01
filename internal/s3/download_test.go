package s3

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cut sends a part of the data from an offset, and closes the connection if it
// is not all of it.
func cut(w http.ResponseWriter, data string, offset, length int) {
	rest := data[offset:]
	w.Header().Set("ETag", `"1"`)
	w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
	if offset > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(data)-1, len(data)))
		w.WriteHeader(http.StatusPartialContent)
	}
	_, _ = io.WriteString(w, rest[:min(length, len(rest))])
	if length < len(rest) {
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
}

func TestResume(t *testing.T) {
	const data = "0123456789"
	tests := []struct {
		name   string
		answer func(w http.ResponseWriter, request int) // after the first one, which sends 4 bytes
		want   string                                   // in the error; empty: it arrives
		ranges []string
	}{
		{"once", func(w http.ResponseWriter, _ int) { cut(w, data, 4, 6) }, "", []string{"", "bytes=4-"}},
		{"many times", func(w http.ResponseWriter, request int) { cut(w, data, 2+request, 1) }, "",
			[]string{"", "bytes=4-", "bytes=5-", "bytes=6-", "bytes=7-", "bytes=8-", "bytes=9-"}},
		{"no data, then some", func(w http.ResponseWriter, request int) {
			if request < attempts {
				cut(w, data, 4, 0)
			}
			cut(w, data, 4, 6)
		}, "", []string{"", "bytes=4-", "bytes=4-", "bytes=4-"}},
		{"never again", func(w http.ResponseWriter, _ int) { cut(w, data, 4, 0) }, "unexpected EOF",
			[]string{"", "bytes=4-", "bytes=4-", "bytes=4-", "bytes=4-"}},
		{"changed", func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusPreconditionFailed) }, "412", []string{"", "bytes=4-"}},
		{"no ranges", func(w http.ResponseWriter, _ int) { cut(w, data, 0, 10) }, "another part", []string{"", "bytes=4-"}},
		{"wrong range", func(w http.ResponseWriter, _ int) { cut(w, data, 3, 7) }, "another part", []string{"", "bytes=4-"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ranges []string
			c := serve(t, func(w http.ResponseWriter, r *http.Request) {
				ranges = append(ranges, r.Header.Get("Range"))
				if len(ranges) == 1 {
					cut(w, data, 0, 4)
				}
				assert.Equal(t, `"1"`, r.Header.Get("If-Match"))
				tt.answer(w, len(ranges))
			})
			body, _, err := c.Open(t.Context(), "a")
			require.NoError(t, err)
			got, err := io.ReadAll(body)
			if tt.want == "" {
				require.NoError(t, err)
				assert.Equal(t, data, string(got))
			} else {
				require.ErrorContains(t, err, tt.want)
				require.ErrorContains(t, err, "unexpected EOF", "why it asked again")
				assert.Equal(t, data[:4], string(got))
				_, again := body.Read(make([]byte, 1))
				assert.Equal(t, err, again)
			}
			require.NoError(t, body.Close())
			assert.Equal(t, tt.ranges, ranges)
		})
	}
}

func TestResumeCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	requests := 0
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		cut(w, strings.Repeat("a", 10), 0, 4)
	})
	body, _, err := c.Open(ctx, "a")
	require.NoError(t, err)
	_, err = io.ReadFull(body, make([]byte, 4))
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(body)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, body.Close())
	assert.Equal(t, 1, requests)
}

// Without an ETag it can't tell whether the rest is of the same object.
func TestResumeWithoutETag(t *testing.T) {
	requests := 0
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "0123")
	})
	_, _, err := c.Get(t.Context(), "a")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, 1, requests)
}
