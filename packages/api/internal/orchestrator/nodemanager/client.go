package nodemanager

import (
	"fmt"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/e2b-dev/infra/packages/api/internal/api"
	"github.com/e2b-dev/infra/packages/api/internal/clusters"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	orchestratorinfo "github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator-info"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
)

var OrchestratorToApiNodeStateMapper = map[orchestratorinfo.ServiceInfoStatus]api.NodeStatus{
	orchestratorinfo.ServiceInfoStatus_Healthy:      api.NodeStatusReady,
	orchestratorinfo.ServiceInfoStatus_Draining:     api.NodeStatusDraining,
	orchestratorinfo.ServiceInfoStatus_Unhealthy:    api.NodeStatusUnhealthy,
	orchestratorinfo.ServiceInfoStatus_Standby:      api.NodeStatusStandby,
	orchestratorinfo.ServiceInfoStatus_ShuttingDown: api.NodeStatusShuttingDown,
}

// createConnections is the number of connections that carry sandbox creates to a
// node, the main one included (see clusters.GRPCClient.SandboxForCreate).
const createConnections = 4

func NewClient(tracerProvider trace.TracerProvider, meterProvider metric.MeterProvider, host string) (*clusters.GRPCClient, error) {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(
			otelgrpc.NewClientHandler(
				otelgrpc.WithTracerProvider(tracerProvider),
				otelgrpc.WithMeterProvider(meterProvider),
			),
		),
		// Timing only: adds the request send and response receive times under
		// the "node.SandboxCreate (gRPC)" phase (see perftrace).
		grpc.WithStatsHandler(perftrace.NewGRPCClientHandler(orchestrator.SandboxService_Create_FullMethodName)),
		grpc.WithKeepaliveParams(
			keepalive.ClientParameters{
				Time:                30 * time.Second, // Send ping every 30s
				Timeout:             5 * time.Second,  // Wait 5s for response
				PermitWithoutStream: true,             // Allow pings even without active streams
			},
		),
	}

	conn, err := grpc.NewClient(host, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to establish GRPC connection: %w", err)
	}

	var createConns []*grpc.ClientConn
	for range createConnections - 1 {
		c, err := grpc.NewClient(host, opts...)
		if err != nil {
			for _, open := range append(createConns, conn) {
				_ = open.Close()
			}

			return nil, fmt.Errorf("failed to establish GRPC connection: %w", err)
		}
		createConns = append(createConns, c)
	}

	return clusters.NewGRPCClient(conn, "orchestrator").WithCreateConnections(createConns...), nil
}
