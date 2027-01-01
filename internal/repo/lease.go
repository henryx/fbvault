package repo

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"fbvault/internal/lock"
	"fbvault/internal/s3"
)

// A lock in a bucket is an object that its owner writes again and again. If it
// has not for leaseTime, by the clock of the server, the owner has died, and
// another command may take the lock. The owner gives up before that, at
// leaseSafe by its own clock.
const (
	leaseTime  = 60 * time.Second
	leaseSafe  = 45 * time.Second
	leaseRenew = 15 * time.Second
	leaseRetry = 3 * time.Second // after an error
	// releaseLimit is how long the release may take.
	releaseLimit = 30 * time.Second
)

var (
	// ErrLostLock means that a command has lost its lock: it could not renew it,
	// or another command took it.
	ErrLostLock = errors.New("the lock in the bucket is lost: the S3 server didn't answer for too long, or stanza-unlock took it")
	// ErrStopped means that stanza-unlock asked a command to stop.
	ErrStopped = errors.New("stanza-unlock asked this command to stop")
)

// leaseContent is the content of the object.
type leaseContent struct {
	lock.Owner
	Token string `json:"token"` // of this time that the lock was taken
	// Count changes each time, and with it the ETag.
	Count int  `json:"count"`
	Stop  bool `json:"stop,omitempty"` // another command asks the owner to stop
}

// lease is a lock in a bucket that this process holds.
type lease struct {
	bucket bucket
	key    string

	end   context.CancelFunc // of the renewals
	ended chan struct{}

	mu      sync.Mutex // protects the fields below
	content leaseContent
	etag    string
	cause   error         // why the command must stop; nil: it need not
	stop    chan struct{} // closed when cause is set
}

func (s bucketStore) acquire(ctx context.Context, path string, owner lock.Owner) (Lock, error) {
	return s.take(ctx, path, owner, "")
}

// anyToken is that of whoever has a lock, for take.
const anyToken = "*"

func (s bucketStore) acquireRunning(ctx context.Context, path string, owner lock.Owner) (Lock, error) {
	return s.take(ctx, path, owner, anyToken)
}

func (s bucketStore) forgetRunning(ctx context.Context, path string) error {
	return s.remove(ctx, path)
}

// take takes a lock that is free, or whose owner has died, or that has the token
// evict, which can be anyToken.
func (s bucketStore) take(ctx context.Context, path string, owner lock.Owner, evict string) (Lock, error) {
	l := &lease{bucket: s.bucket, key: s.key(path), ended: make(chan struct{}), stop: make(chan struct{}),
		content: leaseContent{Owner: owner, Token: rand.Text()}}
	condition := s3.Condition{Missing: true}
	// Each time that another command changes the object meanwhile, look again.
	for range 5 {
		started := time.Now()
		etag, err := l.write(ctx, condition)
		if err == nil {
			// If the answer took too long, the lock may have expired: renew it.
			if time.Since(started) >= leaseSafe {
				condition = s3.Condition{ETag: etag}
				continue
			}
			l.etag = etag
			l.start(ctx, started)
			return l, nil
		}
		if !errors.Is(err, s3.ErrChanged) && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		current, object, err := readLease(ctx, s.bucket, l.key)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			condition = s3.Condition{Missing: true}
		case err != nil:
			return nil, err
		case current.Token == l.content.Token:
			// The answer to a request was lost, and send repeated it. It may have
			// been written long ago: renew it.
			condition = s3.Condition{ETag: object.ETag}
		case object.Age > leaseTime, evict == anyToken, evict != "" && current.Token == evict:
			condition = s3.Condition{ETag: object.ETag}
		default:
			return nil, lock.ErrLocked
		}
	}
	return nil, lock.ErrLocked
}

func readLease(ctx context.Context, b bucket, key string) (leaseContent, s3.Object, error) {
	data, object, err := b.Get(ctx, key)
	if err != nil {
		return leaseContent{}, s3.Object{}, err
	}
	var content leaseContent
	// Without a content that it can read, the lock is of someone unknown.
	_ = json.Unmarshal(data, &content)
	return content, object, nil
}

// write writes the content. Only take and renew call it, never together.
func (l *lease) write(ctx context.Context, condition s3.Condition) (etag string, err error) {
	l.content.Count++
	data, err := json.Marshal(l.content)
	if err != nil {
		return "", fmt.Errorf("describe the lock: %w", err)
	}
	return l.bucket.Put(ctx, l.key, data, condition)
}

// start renews the lock until Release. since is when it was last written, at
// the earliest.
func (l *lease) start(ctx context.Context, since time.Time) {
	ctx, l.end = context.WithCancel(context.WithoutCancel(ctx))
	// It ends when Release calls l.end, or when the lock is lost.
	go func() {
		defer close(l.ended)
		wait := leaseRenew - time.Since(since)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			started := time.Now()
			renewCtx, cancel := context.WithDeadline(ctx, since.Add(leaseSafe))
			err := l.renew(renewCtx)
			cancel()
			switch {
			case err == nil:
				since, wait = started, leaseRenew-time.Since(started)
			case ctx.Err() != nil:
				return
			case errors.Is(err, ErrLostLock) || time.Since(since)+leaseRetry >= leaseSafe:
				l.lose(ErrLostLock)
				return
			default:
				wait = leaseRetry
			}
		}
	}()
}

// renew writes the object again. It returns ErrLostLock if it is of someone
// else.
func (l *lease) renew(ctx context.Context) error {
	l.mu.Lock()
	etag := l.etag
	l.mu.Unlock()
	etag, err := l.write(ctx, s3.Condition{ETag: etag})
	if errors.Is(err, s3.ErrChanged) || errors.Is(err, fs.ErrNotExist) {
		current, object, readErr := readLease(ctx, l.bucket, l.key)
		switch {
		case errors.Is(readErr, fs.ErrNotExist):
			return ErrLostLock
		case readErr != nil:
			return readErr
		case current.Token != l.content.Token:
			return ErrLostLock
		}
		// Of this process: the answer to a request was lost, or someone asks to
		// stop. The lock stays until the command has cleaned up.
		if current.Stop {
			l.content.Stop = true
			l.lose(ErrStopped)
		}
		etag, err = l.write(ctx, s3.Condition{ETag: object.ETag})
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.etag = etag
	return nil
}

func (l *lease) lose(cause error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cause == nil {
		close(l.stop)
	}
	if l.cause == nil || errors.Is(cause, ErrLostLock) {
		l.cause = cause
	}
}

func (l *lease) lost() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cause
}

// Guard implements Lock.
func (l *lease) Guard(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	// It ends when the caller calls the function.
	go func() {
		select {
		case <-ctx.Done():
		case <-l.stop:
			cancel(l.lost())
		}
	}()
	return ctx, func() { cancel(nil) }
}

// Release implements Lock.
func (l *lease) Release(ctx context.Context) error {
	l.end()
	<-l.ended
	cause := l.lost()
	if errors.Is(cause, ErrLostLock) {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseLimit)
	defer cancel()
	err := l.bucket.Delete(ctx, l.key, s3.Condition{ETag: l.etag})
	if errors.Is(err, s3.ErrChanged) {
		// A renewal that was interrupted may have been written, or someone asks to
		// stop: it is still of this process.
		current, object, readErr := readLease(ctx, l.bucket, l.key)
		if err = readErr; err == nil && current.Token == l.content.Token {
			err = l.bucket.Delete(ctx, l.key, s3.Condition{ETag: object.ETag})
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("release the lock, which expires in %s: %w", leaseTime, err))
	}
	return cause
}

func (s bucketStore) holder(ctx context.Context, path string) (lock.Owner, bool, error) {
	content, object, err := readLease(ctx, s.bucket, s.key(path))
	if errors.Is(err, fs.ErrNotExist) {
		return lock.Owner{}, false, nil
	}
	return content.Owner, err == nil && object.Age <= leaseTime, err
}

// askToStop asks the owner of a lock to stop, and returns the token of its lock.
// It returns an empty one if the lock is free.
func (s bucketStore) askToStop(ctx context.Context, path string) (token string, err error) {
	for range 5 {
		content, object, err := readLease(ctx, s.bucket, s.key(path))
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil || content.Stop {
			return content.Token, err
		}
		content.Stop = true
		content.Count++
		data, err := json.Marshal(content)
		if err != nil {
			return "", fmt.Errorf("describe the lock: %w", err)
		}
		_, err = s.bucket.Put(ctx, s.key(path), data, s3.Condition{ETag: object.ETag})
		if !errors.Is(err, s3.ErrChanged) && !errors.Is(err, fs.ErrNotExist) {
			return content.Token, err
		}
	}
	return "", lock.ErrLocked
}
