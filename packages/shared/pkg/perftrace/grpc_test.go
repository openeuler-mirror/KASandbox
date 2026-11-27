package perftrace

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/stats"
)

const healthCheckMethod = "/grpc.health.v1.Health/Check"

func TestGRPCHandlersRecordTransportPhases(t *testing.T) {
	lines := capture(t, true, false)

	// ctx should already carry the arrival time before the handler starts.
	preHandler := make(chan time.Duration, 2)
	server := grpc.NewServer(
		grpc.StatsHandler(NewGRPCServerHandler(healthCheckMethod)),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if arrival, ok := ArrivalTime(ctx); ok {
				preHandler <- time.Since(arrival)
			}

			return handler(ctx, req)
		}),
	)
	healthpb.RegisterHealthServer(server, health.NewServer())

	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(NewGRPCClientHandler(healthCheckMethod)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := healthpb.NewHealthClient(conn)

	ctx, rec := Begin(t.Context(), "api", "CreateSandbox", "sbx-1", time.Now())
	callCtx, endCall := Phase(ctx, "node.SandboxCreate (gRPC)")
	_, err = client.Check(callCtx, &healthpb.HealthCheckRequest{})
	endCall()
	require.NoError(t, err)
	// A call whose ctx carries no Recorder records nothing.
	_, err = client.Check(t.Context(), &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	rec.End(true)

	require.Len(t, preHandler, 2)
	assert.GreaterOrEqual(t, <-preHandler, time.Duration(0))

	require.Len(t, *lines, 1)
	got := summary(t, (*lines)[0]).Phases
	require.Len(t, got, 3)
	call := got[0]
	assert.Equal(t, "grpc.client send", got[1].Name)
	assert.Equal(t, "grpc.client recv", got[2].Name)
	for _, p := range got[1:] {
		assert.Equal(t, call.ID, p.Parent)
		assert.GreaterOrEqual(t, p.DurUs, int64(0))
		assert.GreaterOrEqual(t, p.StartUs, call.StartUs)
		assert.LessOrEqual(t, p.StartUs+p.DurUs, call.StartUs+call.DurUs)
	}

	_, ok := ArrivalTime(NewGRPCServerHandler(healthCheckMethod).TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/grpc.health.v1.Health/List"}))
	assert.False(t, ok)
}

func TestGRPCServerHandlerDisabledIsNoop(t *testing.T) {
	capture(t, false, false)

	_, ok := ArrivalTime(NewGRPCServerHandler(healthCheckMethod).TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: healthCheckMethod}))
	assert.False(t, ok)
}
