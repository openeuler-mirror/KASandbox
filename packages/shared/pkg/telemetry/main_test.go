package telemetry

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	nooplog "go.opentelemetry.io/otel/log/noop"
)

// stuckLogProvider stands for a log batch processor whose collector does not
// answer: its Shutdown returns only when its context ends.
type stuckLogProvider struct {
	nooplog.LoggerProvider
	hadDeadline bool
}

func (p *stuckLogProvider) Shutdown(ctx context.Context) error {
	_, p.hadDeadline = ctx.Deadline()
	<-ctx.Done()

	return ctx.Err()
}

func stuckClient() (*Client, *stuckLogProvider) {
	p := &stuckLogProvider{}

	return &Client{
		LogsProvider: p,
		forceFlush:   func(context.Context) error { return nil },
	}, p
}

// A caller without a deadline (every service passes its run context) gets
// shutdownTimeout, instead of waiting for a collector that does not answer.
//
//nolint:paralleltest // replaces shutdownTimeout
func TestShutdownWithoutADeadlineIsBounded(t *testing.T) {
	old := shutdownTimeout
	shutdownTimeout = 50 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = old })

	c, p := stuckClient()
	start := time.Now()
	err := c.Shutdown(context.Background())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, p.hadDeadline)
	require.Less(t, time.Since(start), 5*time.Second)
}

// A caller's own deadline is kept.
//
//nolint:paralleltest // replaces shutdownTimeout
func TestShutdownKeepsTheCallersDeadline(t *testing.T) {
	old := shutdownTimeout
	shutdownTimeout = time.Hour
	t.Cleanup(func() { shutdownTimeout = old })

	c, _ := stuckClient()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, c.Shutdown(ctx), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 5*time.Second)
}
