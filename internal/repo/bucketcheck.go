package repo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"

	"fbvault/internal/s3"
)

// ErrNoConditions means that two commands could have the lock of a stanza
// together, or none could take it.
var ErrNoConditions = errors.New("the S3 server doesn't support the conditional requests that the lock of a stanza needs")

const (
	conditionMissing = "If-None-Match on a write"
	conditionWrite   = "If-Match on a write"
	conditionDelete  = "If-Match on a delete"
)

// CheckLock checks that the server of the repository has what AcquireLock needs.
// If it has not, the error is ErrNoConditions. Only a server of S3 is checked.
func (r *Repo) CheckLock(ctx context.Context) error {
	s, ok := r.store.(bucketStore)
	if !ok {
		return nil
	}
	if err := s.checkConditions(ctx); err != nil {
		return fmt.Errorf("check the server of the repository: %w", err)
	}
	return nil
}

// checkConditions tries each condition, true and false, on an object of its own.
func (s bucketStore) checkConditions(ctx context.Context) (err error) {
	name := path.Join(lockFolder, "check-"+rand.Text())
	key := s.key(name)
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
		defer cancel()
		err = errors.Join(err, s.remove(cleanCtx, name))
	}()

	// Without conditions: an error here is not about them.
	old, err := s.bucket.Put(ctx, key, []byte("1"), s3.Condition{})
	if err != nil {
		return err
	}
	current, err := s.bucket.Put(ctx, key, []byte("2"), s3.Condition{})
	if err != nil {
		return err
	}

	_, err = s.bucket.Put(ctx, key, []byte("3"), s3.Condition{Missing: true})
	if err := mustBeFalse(conditionMissing, err); err != nil {
		return err
	}
	_, err = s.bucket.Put(ctx, key, []byte("4"), s3.Condition{ETag: old})
	if err := mustBeFalse(conditionWrite, err); err != nil {
		return err
	}
	if err := mustBeFalse(conditionDelete, s.bucket.Delete(ctx, key, s3.Condition{ETag: old})); err != nil {
		return err
	}

	current, err = s.putIf(ctx, key, "5", s3.Condition{ETag: current})
	if err != nil {
		return refusal(conditionWrite, err)
	}
	// It is not there if the answer was lost, and the request sent again.
	if err := s.bucket.Delete(ctx, key, s3.Condition{ETag: current}); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return refusal(conditionDelete, err)
	}
	if _, err := s.putIf(ctx, key, "6", s3.Condition{Missing: true}); err != nil {
		return refusal(conditionMissing, err)
	}
	return nil
}

// putIf writes an object if a condition is true, also if the answer was lost:
// the request is then sent again, and the condition has become false.
func (s bucketStore) putIf(ctx context.Context, key, content string, condition s3.Condition) (etag string, err error) {
	etag, err = s.bucket.Put(ctx, key, []byte(content), condition)
	if errors.Is(err, s3.ErrChanged) {
		if data, object, getErr := s.bucket.Get(ctx, key); getErr == nil && string(data) == content {
			return object.ETag, nil
		}
	}
	return etag, err
}

// mustBeFalse checks the answer to a request whose condition is false.
func mustBeFalse(condition string, err error) error {
	switch {
	case err == nil:
		return fmt.Errorf("%w: it ignores %s", ErrNoConditions, condition)
	case errors.Is(err, s3.ErrChanged):
		return nil
	default:
		return refusal(condition, err)
	}
}

// refusal describes the error of a request with a condition, which may have
// another reason.
func refusal(condition string, err error) error {
	var answer *s3.Error
	if errors.As(err, &answer) {
		switch answer.Status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusConflict,
			http.StatusPreconditionFailed, http.StatusNotImplemented:
			return fmt.Errorf("%w: it refuses %s: %w", ErrNoConditions, condition, err)
		}
	}
	return err
}
