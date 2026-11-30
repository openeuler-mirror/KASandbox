package telemetry

import (
	"context"
	"time"
)

// shutdownTimeout bounds Shutdown when its caller sets no deadline. The batch
// processors flush their queues on the way out and retry a batch the collector
// does not take: with the collector unreachable and the log queue full (32768
// records, logs_ext.go), a graceful stop of the orchestrator waited until
// nomad killed it 10 minutes later. What is not exported by then is dropped.
var shutdownTimeout = 10 * time.Second

func boundShutdown(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, shutdownTimeout)
}
