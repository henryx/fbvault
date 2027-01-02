package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/s3"
)

// oddBucket is a fakeBucket whose server treats the conditions in another way.
type oddBucket struct {
	*fakeBucket
	put, remove func(s3.Condition) (s3.Condition, error)
}

func (o oddBucket) Put(ctx context.Context, key string, data []byte, c s3.Condition) (string, error) {
	c, err := o.put(c)
	if err != nil {
		return "", err
	}
	return o.fakeBucket.Put(ctx, key, data, c)
}

func (o oddBucket) Delete(ctx context.Context, key string, c s3.Condition) error {
	c, err := o.remove(c)
	if err != nil {
		return err
	}
	return o.fakeBucket.Delete(ctx, key, c)
}

func TestCheckLock(t *testing.T) {
	right := func(c s3.Condition) (s3.Condition, error) { return c, nil }
	ignoreMissing := func(c s3.Condition) (s3.Condition, error) { return s3.Condition{ETag: c.ETag}, nil }
	ignoreETag := func(c s3.Condition) (s3.Condition, error) { return s3.Condition{Missing: c.Missing}, nil }
	refuse := func(unwanted func(s3.Condition) bool, status int) func(s3.Condition) (s3.Condition, error) {
		return func(c s3.Condition) (s3.Condition, error) {
			if unwanted(c) {
				return c, &s3.Error{Status: status}
			}
			return c, nil
		}
	}
	missing := func(c s3.Condition) bool { return c.Missing }
	etag := func(c s3.Condition) bool { return c.ETag != "" }
	always := func(s3.Condition) bool { return true }

	tests := []struct {
		name        string
		put, remove func(s3.Condition) (s3.Condition, error)
		want        string // the error; empty: none
		unsupported bool
	}{
		{"right", right, right, "", false},
		{"ignores If-None-Match", ignoreMissing, right, "ignores If-None-Match on a write", true},
		{"ignores If-Match on a write", ignoreETag, right, "ignores If-Match on a write", true},
		{"ignores If-Match on a delete", right, ignoreETag, "ignores If-Match on a delete", true},
		{"refuses If-None-Match", refuse(missing, 501), right, "refuses If-None-Match on a write", true},
		{"refuses If-Match on a write", refuse(etag, 400), right, "refuses If-Match on a write", true},
		{"refuses If-Match on a delete", right, refuse(etag, 501), "refuses If-Match on a delete", true},
		{"finds each condition false", refuse(etag, 412), right, "refuses If-Match on a write", true},
		{"no permission to write", refuse(always, 403), right, "403", false},
		{"no permission to delete", right, refuse(always, 403), "403", false},
		{"fails", refuse(etag, 503), right, "503", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBucket()
			err := (&Repo{store: newBucketStore(oddBucket{b, tt.put, tt.remove}, "p")}).CheckLock(t.Context())
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
			assert.Equal(t, tt.unsupported, errors.Is(err, ErrNoConditions))
			if tt.name != "no permission to delete" {
				assert.Empty(t, b.keys(), "the object of the check is deleted")
			}
		})
	}
}

// A request whose answer is lost is sent again, and then its condition is false.
func TestCheckLockLostAnswer(t *testing.T) {
	for n := 1; n <= 6; n++ {
		b, sent := newFakeBucket(), 0
		odd := oddBucket{b, func(c s3.Condition) (s3.Condition, error) {
			sent++
			b.set(func() { b.losePut = sent == n })
			return c, nil
		}, func(c s3.Condition) (s3.Condition, error) { return c, nil }}
		require.NoError(t, (&Repo{store: newBucketStore(odd, "")}).CheckLock(t.Context()), "write %d", n)
		assert.Empty(t, b.keys())
	}
}

func TestCheckLockCancelled(t *testing.T) {
	b := newFakeBucket()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sent := 0
	odd := oddBucket{b, func(c s3.Condition) (s3.Condition, error) {
		if sent++; sent == 3 {
			cancel()
		}
		return c, nil
	}, func(c s3.Condition) (s3.Condition, error) { return c, nil }}
	require.ErrorIs(t, (&Repo{store: newBucketStore(odd, "")}).CheckLock(ctx), context.Canceled)
	assert.Empty(t, b.keys())
}

func TestCheckLockInFolder(t *testing.T) {
	require.NoError(t, New(t.TempDir()).CheckLock(t.Context()))
}
