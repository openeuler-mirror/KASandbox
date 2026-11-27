package grpc

import (
	"context"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// ObserveConnectionState records how long conn spends in each connectivity
// state under target, like ObserveConnection, but does not register conn for
// the channelz connection gauge. That gauge labels connections by the address
// they dial, so registering a second connection to an address under another
// label would relabel every connection to it. Use this for extra connections
// to an address that another connection already registers: the gauge counts
// them under that connection's label.
func ObserveConnectionState(ctx context.Context, conn *grpc.ClientConn, target string) {
	if conn == nil {
		return
	}
	if target = strings.TrimSpace(target); target == "" {
		target = "unknown"
	}
	if err := initConnectionMetrics(); err != nil {
		logger.L().Warn(ctx, "failed to initialize gRPC connection observability metrics", zap.Error(err))

		return
	}

	go observeConnection(context.WithoutCancel(ctx), conn, target)
}
