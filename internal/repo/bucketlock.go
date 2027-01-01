package repo

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"fbvault/internal/lock"
	"fbvault/internal/s3"
)

// bucketRegister is a register in an object, whose version is its ETag. The
// lock is free if there is none.
type bucketRegister struct {
	bucket bucket
	key    string
}

func (s bucketStore) register(path string) register { return bucketRegister{s.bucket, s.key(path)} }

func (r bucketRegister) read(ctx context.Context) ([]byte, string, time.Duration, error) {
	data, object, err := r.bucket.Get(ctx, r.key)
	return data, object.ETag, object.Age, err
}

func (r bucketRegister) write(ctx context.Context, data []byte, version string) (string, error) {
	etag, err := r.bucket.Put(ctx, r.key, data, s3.Condition{Missing: version == "", ETag: version})
	if errors.Is(err, s3.ErrChanged) || errors.Is(err, fs.ErrNotExist) {
		return "", errChanged
	}
	return etag, err
}

func (r bucketRegister) clear(ctx context.Context, version string) error {
	err := r.bucket.Delete(ctx, r.key, s3.Condition{ETag: version})
	switch {
	case errors.Is(err, s3.ErrChanged):
		return errChanged
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return err
}

func (s bucketStore) acquire(ctx context.Context, path string, owner lock.Owner) (Lock, error) {
	return takeLease(ctx, s.register(path), owner, "")
}

func (s bucketStore) acquireRunning(ctx context.Context, path string, owner lock.Owner) (Lock, error) {
	return takeLease(ctx, s.register(path), owner, anyToken)
}

func (s bucketStore) forgetRunning(ctx context.Context, path string) error {
	return s.remove(ctx, path)
}

func (s bucketStore) holder(ctx context.Context, path string) (lock.Owner, bool, error) {
	return leaseHolder(ctx, s.register(path))
}
