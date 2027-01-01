package s3

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSilence sends a part of an upload to a server that reads 64 KiB of it
// every 20 seconds, by the fake clock.
func TestSilence(t *testing.T) {
	const size, step = 1 << 20, 64 << 10
	tests := []struct {
		name   string
		read   int           // how much the server reads before it does nothing more
		think  time.Duration // before the answer
		failed bool
	}{
		{"slow", size, 0, false},
		{"slow, and the answer too", size, silence - time.Second, false},
		{"stops in the middle", size / 2, 0, true},
		{"no answer", size, 2 * silence, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := testClient(t, Config{Endpoint: "http://localhost", Style: PathStyle})
				transport, ok := c.http.Transport.(*http.Transport)
				require.True(t, ok)
				var servers sync.WaitGroup
				defer servers.Wait() // the fake clock stops at the end of the test
				transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
					ours, theirs := net.Pipe()
					// It ends after its answer, or when it finds the connection closed.
					servers.Go(func() {
						defer func() { _ = theirs.Close() }()
						r, err := http.ReadRequest(bufio.NewReader(theirs))
						if err != nil {
							return
						}
						for range tt.read / step {
							time.Sleep(20 * time.Second)
							if _, err := io.CopyN(io.Discard, r.Body, step); err != nil {
								return
							}
						}
						if tt.read < size {
							time.Sleep(time.Hour)
							return
						}
						time.Sleep(tt.think)
						_, _ = io.WriteString(theirs, "HTTP/1.1 200 OK\r\nETag: x\r\nContent-Length: 0\r\n\r\n")
					})
					return newSilentConn(ours), nil
				}
				defer transport.CloseIdleConnections()

				start := time.Now()
				etag, err := c.Put(t.Context(), "a", make([]byte, size), Condition{})
				if !tt.failed {
					require.NoError(t, err)
					assert.Equal(t, "x", etag)
					assert.Greater(t, time.Since(start), silence)
					return
				}
				require.Error(t, err)
				// Of the data that moves and of the silence after it, for each attempt.
				assert.Less(t, time.Since(start), attempts*(6*time.Minute+silence+time.Minute))
			})
		})
	}
}

func TestSilentDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ours, theirs := net.Pipe()
		defer func() { _ = theirs.Close() }()
		c := newSilentConn(ours)
		defer func() { _ = c.Close() }()
		go func() {
			time.Sleep(silence - time.Second)
			_, _ = theirs.Write([]byte("a"))
		}()
		_, err := c.Read(make([]byte, 1))
		require.NoError(t, err)
		time.Sleep(2 * silence) // the reader may take its time
		start := time.Now()
		_, err = c.Read(make([]byte, 1))
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		assert.Equal(t, silence, time.Since(start))
	})
}
