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
)

// A lock on a server is a register that its owner writes again and again. If it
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
	ErrLostLock = errors.New("the lock in the repository is lost: its server didn't answer for too long, or stanza-unlock took it")
	// ErrStopped means that stanza-unlock asked a command to stop.
	ErrStopped = errors.New("stanza-unlock asked this command to stop")
)

// errChanged means that a register has not the expected version.
var errChanged = errors.New("the lock has changed")

// register keeps the content of a lock on a server. Of the writes that expect
// the same version, at most one succeeds.
type register interface {
	// read returns the content, its version, and its age by the clock of the
	// server. If the lock is free, the error is fs.ErrNotExist.
	read(ctx context.Context) (data []byte, version string, age time.Duration, err error)
	// write replaces the content that has a version, or takes a free lock if the
	// version is empty, and returns the new version. Otherwise the error is
	// errChanged, also if it did write, but the answer was lost.
	write(ctx context.Context, data []byte, version string) (string, error)
	// clear frees the lock if it has a version, or returns errChanged. It is not
	// an error if it is free.
	clear(ctx context.Context, version string) error
}

// leaseContent is the content of a register.
type leaseContent struct {
	lock.Owner
	Token string `json:"token"` // of this time that the lock was taken
	// Count changes each time, and with it the ETag of an object.
	Count int  `json:"count"`
	Stop  bool `json:"stop,omitempty"` // another command asks the owner to stop
}

// lease is a lock on a server that this process holds.
type lease struct {
	register register

	end   context.CancelFunc // of the renewals
	ended chan struct{}

	mu      sync.Mutex // protects the fields below
	content leaseContent
	version string
	cause   error         // why the command must stop; nil: it need not
	stop    chan struct{} // closed when cause is set
}

// anyToken is that of whoever has a lock, for takeLease.
const anyToken = "*"

// takeLease takes a lock that is free, or whose owner has died, or that has the
// token evict, which can be anyToken.
func takeLease(ctx context.Context, r register, owner lock.Owner, evict string) (Lock, error) {
	l := &lease{register: r, ended: make(chan struct{}), stop: make(chan struct{}),
		content: leaseContent{Owner: owner, Token: rand.Text()}}
	expected := ""
	// Each time that another command changes the lock meanwhile, look again.
	for range 5 {
		started := time.Now()
		version, err := l.write(ctx, expected)
		if err == nil {
			// If the answer took too long, the lock may have expired: renew it.
			if expected = version; time.Since(started) >= leaseSafe {
				continue
			}
			l.version = version
			l.start(ctx, started)
			return l, nil
		}
		if !errors.Is(err, errChanged) {
			return nil, err
		}
		current, version, age, err := readLease(ctx, r)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			expected = ""
		case err != nil:
			return nil, err
		case current.Token == l.content.Token:
			// It did write, but the answer was lost, and it may have been long ago:
			// renew it.
			expected = version
		case age > leaseTime, evict == anyToken, evict != "" && current.Token == evict:
			expected = version
		default:
			return nil, lock.ErrLocked
		}
	}
	return nil, lock.ErrLocked
}

func readLease(ctx context.Context, r register) (content leaseContent, version string, age time.Duration, err error) {
	data, version, age, err := r.read(ctx)
	if err != nil {
		return leaseContent{}, "", 0, err
	}
	// Without a content that it can read, the lock is of someone unknown.
	_ = json.Unmarshal(data, &content)
	return content, version, age, nil
}

// write writes the content. Only takeLease and renew call it, never together.
func (l *lease) write(ctx context.Context, expected string) (version string, err error) {
	l.content.Count++
	data, err := json.Marshal(l.content)
	if err != nil {
		return "", fmt.Errorf("describe the lock: %w", err)
	}
	return l.register.write(ctx, data, expected)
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

// renew writes the content again. It returns ErrLostLock if the lock is of
// someone else.
func (l *lease) renew(ctx context.Context) error {
	l.mu.Lock()
	version := l.version
	l.mu.Unlock()
	version, err := l.write(ctx, version)
	if errors.Is(err, errChanged) {
		current, found, _, readErr := readLease(ctx, l.register)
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
		version, err = l.write(ctx, found)
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.version = version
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
	if err := l.lost(); errors.Is(err, ErrLostLock) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseLimit)
	defer cancel()
	err := l.register.clear(ctx, l.version)
	for range 5 {
		if !errors.Is(err, errChanged) {
			break
		}
		// A renewal that was interrupted may have been written, or someone asks to
		// stop: it is still of this process.
		current, version, _, readErr := readLease(ctx, l.register)
		if err = readErr; err == nil && current.Token == l.content.Token {
			err = l.register.clear(ctx, version)
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("release the lock, which expires in %s: %w", leaseTime, err)
	}
	return nil
}

// leaseHolder tells whether a lock is held, and by whom: empty if unknown.
func leaseHolder(ctx context.Context, r register) (owner lock.Owner, held bool, err error) {
	content, _, age, err := readLease(ctx, r)
	if errors.Is(err, fs.ErrNotExist) {
		return lock.Owner{}, false, nil
	}
	return content.Owner, err == nil && age <= leaseTime, err
}

// askLeaseToStop asks the owner of a lock to stop, and returns the token of its
// lock. It returns an empty one if the lock is free.
func askLeaseToStop(ctx context.Context, r register) (token string, err error) {
	for range 5 {
		content, version, _, err := readLease(ctx, r)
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
		if _, err = r.write(ctx, data, version); !errors.Is(err, errChanged) {
			return content.Token, err
		}
	}
	return "", lock.ErrLocked
}
