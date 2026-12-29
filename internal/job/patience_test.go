package job

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// moodyServer answers, or not, as answers tells at each time.
type moodyServer struct {
	fakeServer
	answers func() bool
}

func (s moodyServer) Version(ctx context.Context) (string, error) {
	if s.answers() {
		return "test", nil
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestInsist(t *testing.T) {
	errServer := errors.New("server error")
	tests := []struct {
		name    string
		takes   time.Duration
		answers func(time.Duration) bool
		err     error // of the request, if it ends by itself
		want    error
		after   time.Duration // at the most
	}{
		{"short", time.Second, func(time.Duration) bool { return false }, nil, nil, time.Second},
		{"error", time.Second, func(time.Duration) bool { return true }, errServer, errServer, time.Second},
		{"long, and it answers", 5 * time.Hour, func(time.Duration) bool { return true }, nil, nil, 5 * time.Hour},
		{"long, and it answers now and then", 5 * time.Hour,
			func(at time.Duration) bool { return at%(100*time.Second) < 20*time.Second }, nil, nil, 5 * time.Hour},
		{"silent", 5 * time.Hour, func(time.Duration) bool { return false }, nil, errSilent, 3 * time.Minute},
		{"silent after an hour", 5 * time.Hour, func(at time.Duration) bool { return at < time.Hour }, nil, errSilent, time.Hour + 3*time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				server := moodyServer{answers: func() bool { return tt.answers(time.Since(start)) }}
				err := defaultPatience().insist(t.Context(), slog.New(slog.DiscardHandler), server, "test", func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(tt.takes):
						return tt.err
					}
				})
				if tt.want == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tt.want)
				}
				assert.LessOrEqual(t, time.Since(start), tt.after)
			})
		})
	}
}
