package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"fbvault/internal/firebird"
)

// patience tells how long to wait for a request that can rightly take long.
type patience struct {
	every   time.Duration // how often to check that the server answers
	timeout time.Duration // of a check
	limit   time.Duration // without an answer, before giving up
}

// defaultPatience is for the lock and the unlock of a database. An unlock can
// rightly take long, but the server answers other requests meanwhile.
func defaultPatience() patience {
	return patience{every: 15 * time.Second, timeout: 15 * time.Second, limit: 2 * time.Minute}
}

var errSilent = errors.New("the server doesn't answer any more")

// insist calls do with a context that is done when ctx is, or when the server
// has not answered other requests for too long. what is for the logs.
func (p patience) insist(ctx context.Context, logger *slog.Logger, server Server, what string, do func(context.Context) error) error {
	doCtx, cancel := context.WithCancelCause(ctx)
	watched := make(chan struct{})
	// It ends when doCtx is done, at the latest after do.
	go func() {
		defer close(watched)
		if p.watch(doCtx, logger, server, what) {
			cancel(errSilent)
		}
	}()
	err := do(doCtx)
	silent := errors.Is(context.Cause(doCtx), errSilent)
	cancel(nil)
	<-watched
	if err != nil && silent {
		return fmt.Errorf("%w: %w", errSilent, err)
	}
	return err
}

// watch returns true when the server has not answered for too long, or false
// when ctx is done.
func (p patience) watch(ctx context.Context, logger *slog.Logger, server Server, what string) bool {
	ticker := time.NewTicker(p.every)
	defer ticker.Stop()
	last := time.Now()
	for first := true; ; first = false {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		if first {
			logger.Info("still waiting for the server: a second interruption ends fbvault at once, and can leave the database locked", "for", what)
		}
		err := p.check(ctx, server)
		switch {
		case ctx.Err() != nil:
			return false
		case err == nil || firebird.Refused(err): // an answer too
			last = time.Now()
		case time.Since(last) >= p.limit:
			return true
		default:
			logger.Warn("the server doesn't answer", "for", what, "error", err)
		}
	}
}

func (p patience) check(ctx context.Context, server Server) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	_, err := server.Version(ctx)
	return err
}
