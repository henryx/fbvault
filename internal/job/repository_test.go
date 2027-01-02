package job

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/repo"
)

// fakeLock is a lock whose guarded context ends with a cause, if it is not nil.
type fakeLock struct{ cause, release error }

func (l fakeLock) Guard(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	if l.cause != nil {
		cancel(l.cause)
	}
	return ctx, func() { cancel(nil) }
}

func (l fakeLock) Release(context.Context) error { return l.release }

func TestGuard(t *testing.T) {
	failed := errors.New("failed")
	tests := []struct {
		name string
		lock fakeLock
		err  error // of the command
		want []error
		not  error
	}{
		{"ended", fakeLock{}, nil, nil, nil},
		{"failed", fakeLock{}, failed, []error{failed}, repo.ErrStopped},
		{"asked to stop after its work", fakeLock{cause: repo.ErrStopped}, nil, nil, nil},
		{"stopped", fakeLock{cause: repo.ErrStopped}, context.Canceled, []error{context.Canceled, repo.ErrStopped}, nil},
		{"lost the lock after its work", fakeLock{cause: repo.ErrLostLock, release: repo.ErrLostLock}, nil, []error{repo.ErrLostLock}, repo.ErrStopped},
		{"lost the lock", fakeLock{cause: repo.ErrLostLock, release: repo.ErrLostLock}, failed, []error{failed, repo.ErrLostLock}, repo.ErrStopped},
		{"asked to stop, and not released", fakeLock{cause: repo.ErrStopped, release: failed}, nil, []error{failed}, repo.ErrStopped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, release := guard(t.Context(), tt.lock)
			assert.Equal(t, tt.lock.cause, context.Cause(ctx))
			err := release(tt.err)
			require.Error(t, ctx.Err())
			if tt.want == nil {
				require.NoError(t, err)
				return
			}
			for _, want := range tt.want {
				require.ErrorIs(t, err, want)
			}
			if tt.not != nil {
				assert.NotErrorIs(t, err, tt.not)
			}
		})
	}
}
