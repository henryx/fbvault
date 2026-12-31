package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	mebibyte = 1024 * 1024
	maxParts = 10000 // of an upload
	// abortLimit is how long the abort of an upload may take after a
	// cancellation.
	abortLimit = 30 * time.Second
)

// partSize returns the size of a part of an upload, by its position from 0. The
// size of the object is not known in advance, and it has at most maxParts, so
// the parts grow: small objects take little memory, and there is room for 3 TB.
func partSize(n int) int { return 16 * mebibyte * (1 + n/250) }

var errTooLarge = errors.New("the object is too large")

type part struct {
	PartNumber int
	ETag       string
}

// Upload writes an object of any size with what src has. If it fails, there is
// no object.
func (c *Client) Upload(ctx context.Context, key string, src io.Reader) (err error) {
	var upload struct{ UploadId string } //nolint:revive // the name in the answer
	if err := c.sendXML(ctx, request{method: http.MethodPost, key: key, query: url.Values{"uploads": {""}}}, &upload); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortLimit)
			defer cancel()
			err = errors.Join(err, c.abort(abortCtx, key, upload.UploadId))
		}
	}()

	var parts []part
	var buffer bytes.Buffer
	for last := false; !last; {
		if len(parts) == maxParts {
			return c.wrap(errTooLarge)
		}
		size := int64(c.partSize(len(parts)))
		buffer.Reset()
		n, err := io.CopyN(&buffer, src, size)
		if err != nil && !errors.Is(err, io.EOF) {
			return err //nolint:wrapcheck // of src
		}
		last = n < size
		if last && n == 0 && len(parts) > 0 {
			break
		}
		number := len(parts) + 1
		response, err := c.send(ctx, request{method: http.MethodPut, key: key, body: buffer.Bytes(),
			query: url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {upload.UploadId}}})
		if err != nil {
			return err
		}
		if err := c.discard(response); err != nil {
			return err
		}
		parts = append(parts, part{PartNumber: number, ETag: response.Header.Get("ETag")})
	}
	body, err := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}{Part: parts})
	if err != nil {
		return fmt.Errorf("describe the upload: %w", err)
	}
	var done struct{ ETag string }
	return c.sendXML(ctx, request{method: http.MethodPost, key: key, body: body, query: url.Values{"uploadId": {upload.UploadId}}}, &done)
}

// abort deletes the parts of an upload. It is not an error if there is none.
func (c *Client) abort(ctx context.Context, key, id string) error {
	response, err := c.send(ctx, request{method: http.MethodDelete, key: key, query: url.Values{"uploadId": {id}}})
	var answer *Error
	if errors.As(err, &answer) && answer.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("abort the upload: %w", err)
	}
	return c.discard(response)
}

// AbortUploads deletes the parts of the uploads that a killed process left, of
// the objects whose keys start with a prefix.
func (c *Client) AbortUploads(ctx context.Context, prefix string) error {
	query := url.Values{"uploads": {""}, "prefix": {prefix}}
	for {
		var page struct {
			IsTruncated                       bool
			NextKeyMarker, NextUploadIdMarker string                           //nolint:revive // the names in the answer
			Upload                            []struct{ Key, UploadId string } //nolint:revive // the names in the answer
		}
		if err := c.sendXML(ctx, request{method: http.MethodGet, query: query}, &page); err != nil {
			return err
		}
		for _, u := range page.Upload {
			if err := c.abort(ctx, u.Key, u.UploadId); err != nil {
				return err
			}
		}
		if !page.IsTruncated || page.NextKeyMarker == "" {
			return nil
		}
		query.Set("key-marker", page.NextKeyMarker)
		query.Set("upload-id-marker", page.NextUploadIdMarker)
	}
}
