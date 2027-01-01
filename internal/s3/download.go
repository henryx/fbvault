package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// download is the data of an object. If the connection is lost, it asks for the
// rest of the same object and goes on. It is not safe for concurrent use.
type download struct {
	// rest asks for the data from an offset, after a pause.
	rest func(offset int64, pause time.Duration) (io.ReadCloser, error)
	// pause is before the second request in a row; it then doubles.
	pause time.Duration

	body   io.ReadCloser // nil after an error
	offset int64         // of the next byte
	failed int           // how many requests for the rest in a row brought no data
	err    error         // of body, or why there is none
}

// Open returns the data of an object, which the caller must close. It arrives as
// long as ctx is not done.
func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, Object, error) {
	response, err := c.send(ctx, request{method: http.MethodGet, key: key})
	if err != nil {
		return nil, Object{}, err
	}
	object := objectOf(response)
	if object.ETag == "" {
		return response.Body, object, nil // the rest may be of another object
	}
	return &download{
		rest: func(offset int64, pause time.Duration) (io.ReadCloser, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(pause):
			}
			// Both may have been ready.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return c.openRest(ctx, key, object.ETag, offset)
		},
		pause: c.pause,
		body:  response.Body,
	}, object, nil
}

var errRange = errors.New("the server sent another part of the object: it must support the header Range")

// openRest returns the data of an object from an offset, if it still has an
// ETag.
func (c *Client) openRest(ctx context.Context, key, etag string, offset int64) (io.ReadCloser, error) {
	header := Condition{ETag: etag}.headers()
	from := strconv.FormatInt(offset, 10) + "-"
	header.Set("Range", "bytes="+from)
	response, err := c.send(ctx, request{method: http.MethodGet, key: key, header: header})
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusPartialContent || !strings.HasPrefix(response.Header.Get("Content-Range"), "bytes "+from) {
		return nil, c.wrap(errors.Join(errRange, response.Body.Close()))
	}
	return response.Body, nil
}

func (d *download) Read(p []byte) (int, error) {
	for {
		if d.err != nil && !d.resume() {
			return 0, d.err
		}
		n, err := d.body.Read(p)
		d.offset += int64(n)
		if n > 0 {
			d.failed = 0
		}
		if err == nil || errors.Is(err, io.EOF) {
			return n, err
		}
		d.err = err
		if n > 0 {
			return n, nil // the next call goes on
		}
	}
}

// resume asks for the rest of the data after an error of the connection. It
// returns false if there is none, now and later: err then says why.
func (d *download) resume() bool {
	if d.body == nil {
		return false
	}
	_ = d.body.Close() // it has failed already
	d.body = nil
	if d.failed == attempts {
		return false
	}
	var pause time.Duration
	if d.failed > 0 {
		pause = d.pause << (d.failed - 1)
	}
	d.failed++
	body, err := d.rest(d.offset, pause)
	if err != nil {
		d.err = fmt.Errorf("%w, and can't go on from there: %w", d.err, err)
		return false
	}
	d.body, d.err = body, nil
	return true
}

func (d *download) Close() error {
	if d.body == nil {
		return nil
	}
	return d.body.Close()
}
