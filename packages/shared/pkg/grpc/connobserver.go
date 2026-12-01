package grpc

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

var (
	meter = otel.Meter("github.com/e2b-dev/infra/packages/shared/pkg/grpc")

	connectionMetricsOnce sync.Once

	connectionStateDuration metric.Int64Histogram
	errConnectionMetrics    error
)

func initConnectionMetrics() error {
	connectionMetricsOnce.Do(func() {
		connectionStateDuration, errConnectionMetrics = meter.Int64Histogram(
			"grpc.client.connection.state.duration",
			metric.WithDescription("Time spent in each gRPC client connectivity state before transitioning"),
			metric.WithUnit("ms"),
		)
		if errConnectionMetrics != nil {
			return
		}
	})

	return errConnectionMetrics
}

func ObserveConnection(ctx context.Context, conn *grpc.ClientConn, target string) {
	observeConnectionAs(ctx, conn, target, true)
}

// ObserveConnectionState records how long conn spends in each connectivity
// state under target, like ObserveConnection, but does not register conn for
// the channelz connection gauge. That gauge labels connections by the address
// they dial, so registering a second connection to an address under another
// label would relabel every connection to it. Use this for extra connections
// to an address that another connection already registers: the gauge counts
// them under that connection's label.
func ObserveConnectionState(ctx context.Context, conn *grpc.ClientConn, target string) {
	observeConnectionAs(ctx, conn, target, false)
}

func observeConnectionAs(ctx context.Context, conn *grpc.ClientConn, target string, registerChannelz bool) {
	if conn == nil {
		return
	}

	target = strings.TrimSpace(target)
	if target == "" {
		target = "unknown"
	}

	if registerChannelz {
		RegisterChannelzTarget(conn, target)
	}

	if err := initConnectionMetrics(); err != nil {
		logger.L().Warn(ctx, "failed to initialize gRPC connection observability metrics", zap.Error(err))

		return
	}

	observeCtx := context.WithoutCancel(ctx)

	go observeConnection(observeCtx, conn, target)
}

func observeConnection(ctx context.Context, conn *grpc.ClientConn, target string) {
	state := conn.GetState()
	// Guard against a race where the connection is already shut down between the go-launch and the first GetState() call.
	// Shutdown is a terminal state — WaitForStateChange would block forever on an uncancellable context.
	if state == connectivity.Shutdown {
		return
	}

	stateStart := time.Now()

	for {
		if !conn.WaitForStateChange(ctx, state) {
			recordStateDuration(ctx, target, state, time.Since(stateStart))

			return
		}

		nextState := conn.GetState()
		recordStateDuration(ctx, target, state, time.Since(stateStart))

		if nextState == connectivity.Shutdown {
			return
		}

		state = nextState
		stateStart = time.Now()
	}
}

func recordStateDuration(ctx context.Context, target string, state connectivity.State, duration time.Duration) {
	connectionStateDuration.Record(ctx, duration.Milliseconds(), metric.WithAttributes(
		attribute.String("grpc.target", target),
		attribute.String(labelGRPCConnectivityState, state.String()),
	))
}
