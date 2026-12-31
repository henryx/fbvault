package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"

func testClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	cfg.Key, cfg.Secret = "AKIAIOSFODNN7EXAMPLE", secret
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.Bucket == "" {
		cfg.Bucket = "examplebucket"
	}
	c, err := New(cfg)
	require.NoError(t, err)
	c.pause = time.Millisecond
	return c
}

// The examples of the documentation of Amazon S3, "Signature Calculations for
// the Authorization Header".
func TestSignature(t *testing.T) {
	c := testClient(t, Config{Endpoint: "https://s3.amazonaws.com", Style: HostStyle})
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		request request
		want    string
	}{
		{"object", request{method: http.MethodGet, key: "test.txt", header: http.Header{"Range": {"bytes=0-9"}}},
			"f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"list", request{method: http.MethodGet, query: url.Values{"max-keys": {"2"}, "prefix": {"J"}}},
			"34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := c.newRequest(t.Context(), tt.request, now)
			require.NoError(t, err)
			_, signature, _ := strings.Cut(r.Header.Get("Authorization"), "Signature=")
			assert.Equal(t, tt.want, signature)
		})
	}
}

func TestURLs(t *testing.T) {
	tests := []struct{ endpoint, style, key, want string }{
		{"", HostStyle, "a/b", "https://b1.s3.eu-south-1.amazonaws.com/a/b"},
		{"", PathStyle, "a/b", "https://s3.eu-south-1.amazonaws.com/b1/a/b"},
		{"https://minio.example.com:9000", PathStyle, "a", "https://minio.example.com:9000/b1/a"},
		{"http://minio.example.com:9000/", HostStyle, "a", "http://b1.minio.example.com:9000/a"},
		{"https://h", PathStyle, "%2Fdata%2Fà b+c", "https://h/b1/%252Fdata%252F%C3%A0%20b%2Bc"},
		{"https://h", PathStyle, "", "https://h/b1/"},
	}
	for _, tt := range tests {
		c := testClient(t, Config{Endpoint: tt.endpoint, Style: tt.style, Region: "eu-south-1", Bucket: "b1"})
		r, err := c.newRequest(t.Context(), request{method: http.MethodGet, key: tt.key}, time.Now())
		require.NoError(t, err)
		assert.Equal(t, tt.want, r.URL.String())
	}
}

func TestEndpoints(t *testing.T) {
	for _, wrong := range []string{"minio:9000", "ftp://h", "https://", "https://user:pass@h", "https://h/path", "https://h?a=b", "https://h\n"} {
		_, err := ParseEndpoint(wrong)
		require.Error(t, err, wrong)
		assert.NotContains(t, err.Error(), "pass@")
	}
}

// serve returns a client of a server that answers with handler.
func serve(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return testClient(t, Config{Endpoint: server.URL, Style: PathStyle})
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		is       error
		want     string
		requests int
	}{
		{"missing", 404, "<Error><Code>NoSuchKey</Code><Message>no key</Message></Error>", fs.ErrNotExist, "NoSuchKey: no key", 1},
		{"missing bucket", 404, "<Error><Code>NoSuchBucket</Code></Error>", nil, "NoSuchBucket", 1},
		{"changed", 412, "", ErrChanged, "412", 1},
		{"refused", 403, "<Error><Code>AccessDenied</Code></Error>", nil, "AccessDenied", 1},
		{"redirected", 301, "", nil, "region", 1},
		{"busy", 503, "not XML", nil, "503 Service Unavailable", attempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			c := serve(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				answer(tt.status, tt.body)(w, r)
			})
			_, _, err := c.Get(t.Context(), "a")
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "examplebucket")
			assert.NotContains(t, err.Error(), secret)
			assert.Equal(t, tt.requests, requests)
			for _, target := range []error{fs.ErrNotExist, ErrChanged} {
				assert.Equal(t, errors.Is(target, tt.is), errors.Is(err, target), target)
			}
		})
	}
}

func TestRetry(t *testing.T) {
	requests := 0
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests < attempts {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "data", string(data), "all of it, each time")
		w.Header().Set("ETag", `"1"`)
	})
	etag, err := c.Put(t.Context(), "a", []byte("data"), Condition{})
	require.NoError(t, err)
	assert.Equal(t, `"1"`, etag)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.Put(ctx, "a", nil, Condition{})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestConditions(t *testing.T) {
	var got http.Header
	c := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header })
	_, err := c.Put(t.Context(), "a", nil, Condition{Missing: true})
	require.NoError(t, err)
	assert.Equal(t, "*", got.Get("If-None-Match"))
	require.NoError(t, c.Delete(t.Context(), "a", Condition{ETag: `"1"`}))
	assert.Equal(t, `"1"`, got.Get("If-Match"))
}

func TestAge(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		// The clock of the server is wrong.
		w.Header().Set("Date", "Fri, 24 May 2013 00:01:30 GMT")
		w.Header().Set("Last-Modified", "Fri, 24 May 2013 00:00:00 GMT")
	})
	_, o, err := c.Get(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, o.Age)
}

func TestListPages(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body := `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>a+b/=</NextContinuationToken><Contents><Key>p/1</Key></Contents></ListBucketResult>`
		if r.URL.Query().Get("continuation-token") == "a+b/=" {
			body = `<ListBucketResult><Contents><Key>p/2</Key></Contents><CommonPrefixes><Prefix>p/f/</Prefix></CommonPrefixes></ListBucketResult>`
		}
		answer(http.StatusOK, body)(w, r)
	})
	keys, folders, err := c.List(t.Context(), "p/", "/")
	require.NoError(t, err)
	assert.Equal(t, []string{"p/1", "p/2"}, keys)
	assert.Equal(t, []string{"p/f/"}, folders)
}

// uploads is a server that has the parts of one upload.
type uploads struct {
	parts    []string
	failPart int // which one it refuses; 0: none
	complete string
	aborted  bool
	object   string
}

func (u *uploads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	data, _ := io.ReadAll(r.Body)
	switch {
	case query.Has("uploads"):
		_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>id/1</UploadId></InitiateMultipartUploadResult>")
	case query.Get("uploadId") != "id/1":
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPut:
		if len(u.parts)+1 == u.failPart {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		u.parts = append(u.parts, string(data))
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, len(u.parts)))
	case r.Method == http.MethodDelete:
		u.aborted = true
	default:
		if u.complete == "" {
			u.object = strings.Join(u.parts, "")
			u.complete = "<CompleteMultipartUploadResult/>"
		}
		_, _ = io.WriteString(w, u.complete)
	}
}

func TestUpload(t *testing.T) {
	broken := errors.New("disk broken")
	tests := []struct {
		name   string
		src    io.Reader
		server uploads
		parts  []string
		want   string
	}{
		{"parts", strings.NewReader("aabbbbcc"), uploads{}, []string{"aa", "bbbb", "cc"}, ""},
		{"exact", strings.NewReader("aabbbb"), uploads{}, []string{"aa", "bbbb"}, ""},
		{"empty", strings.NewReader(""), uploads{}, []string{""}, ""},
		{"part refused", strings.NewReader("aabbbbcc"), uploads{failPart: 2}, []string{"aa"}, "403"},
		{"source broken", io.MultiReader(strings.NewReader("aab"), iotest.ErrReader(broken)), uploads{}, []string{"aa"}, "disk broken"},
		{"failure in a success", strings.NewReader("aa"), uploads{complete: "<Error><Code>InternalError</Code></Error>"}, []string{"aa"}, "InternalError"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := tt.server
			c := serve(t, server.ServeHTTP)
			c.partSize = func(n int) int { return 2 * (n + 1) }
			err := c.Upload(t.Context(), "a", tt.src)
			assert.Equal(t, tt.parts, server.parts)
			assert.Equal(t, tt.want != "", server.aborted)
			if tt.want != "" {
				require.ErrorContains(t, err, tt.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, strings.Join(tt.parts, ""), server.object)
		})
	}
}

func TestPartSizes(t *testing.T) {
	total := 0
	for n := range maxParts {
		total += partSize(n)
	}
	assert.Greater(t, total, 3_000_000_000_000)
	assert.Equal(t, 16*mebibyte, partSize(0))
}
