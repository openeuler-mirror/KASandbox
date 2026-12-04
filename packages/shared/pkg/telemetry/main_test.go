package telemetry

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	nooplog "go.opentelemetry.io/otel/log/noop"
)

// stuckLogProvider's Shutdown returns only when its context ends, as with a collector that does not answer.
type stuckLogProvider struct {
	nooplog.LoggerProvider
	hadDeadline bool
}

func (p *stuckLogProvider) Shutdown(ctx context.Context) error {
	_, p.hadDeadline = ctx.Deadline()
	<-ctx.Done()

	return ctx.Err()
}

//nolint:paralleltest // replaces shutdownTimeout
func TestShutdownIsBounded(t *testing.T) {
	old := shutdownTimeout
	t.Cleanup(func() { shutdownTimeout = old })
	shutdown := func(name string, timeout time.Duration, ctx context.Context) {
		shutdownTimeout = timeout
		p := &stuckLogProvider{}
		c := &Client{LogsProvider: p, forceFlush: func(context.Context) error { return nil }}
		start := time.Now()
		require.ErrorIs(t, c.Shutdown(ctx), context.DeadlineExceeded, name)
		require.True(t, p.hadDeadline, name)
		require.Less(t, time.Since(start), 5*time.Second, name)
	}
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	shutdown("by the caller's deadline", time.Hour, short)
	shutdown("without a deadline", 50*time.Millisecond, t.Context())
}
