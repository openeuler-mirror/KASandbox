package clusters

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	e2bgrpc "github.com/e2b-dev/infra/packages/shared/pkg/grpc"
	orchestratorgrpc "github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	infogrpc "github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator-info"
	templatemanagergrpc "github.com/e2b-dev/infra/packages/shared/pkg/grpc/template-manager"
)

type GRPCClient struct {
	Info     infogrpc.InfoServiceClient
	Sandbox  orchestratorgrpc.SandboxServiceClient
	Volumes  orchestratorgrpc.VolumeServiceClient
	Template templatemanagergrpc.TemplateServiceClient

	Connection *grpc.ClientConn

	createConns   []*grpc.ClientConn
	createClients []orchestratorgrpc.SandboxServiceClient
	createNext    atomic.Uint32
	observeTarget string
}

func NewGRPCClient(conn *grpc.ClientConn, observeTarget string) *GRPCClient {
	return &GRPCClient{
		Connection:    conn,
		Info:          infogrpc.NewInfoServiceClient(conn),
		Sandbox:       orchestratorgrpc.NewSandboxServiceClient(conn),
		Volumes:       orchestratorgrpc.NewVolumeServiceClient(conn),
		Template:      templatemanagergrpc.NewTemplateServiceClient(conn),
		observeTarget: observeTarget,
	}
}

// WithCreateConnections adds connections that share the sandbox creates with the main one.
func (a *GRPCClient) WithCreateConnections(conns ...*grpc.ClientConn) *GRPCClient {
	a.createConns = conns
	a.createClients = []orchestratorgrpc.SandboxServiceClient{a.Sandbox}
	for _, conn := range conns {
		a.createClients = append(a.createClients, orchestratorgrpc.NewSandboxServiceClient(conn))
	}

	return a
}

// SandboxForCreate returns the sandbox client for the next create, round-robin: one HTTP/2 connection
// has a single writer goroutine on the client and a single reader on the server, where a burst queues.
func (a *GRPCClient) SandboxForCreate() orchestratorgrpc.SandboxServiceClient {
	if len(a.createClients) == 0 {
		return a.Sandbox
	}
	i := int(a.createNext.Add(1) % uint32(len(a.createClients)))
	// A create on a connection in TRANSIENT_FAILURE or SHUTDOWN fails Unavailable unsent and placement then
	// excludes the node; send that turn over the main connection (createClients[0]), which node status checks.
	if i > 0 {
		switch a.createConns[i-1].GetState() {
		case connectivity.TransientFailure, connectivity.Shutdown:
			return a.Sandbox
		}
	}

	return a.createClients[i]
}

const createObserveSuffix = "-create"

func (a *GRPCClient) Init(ctx context.Context) {
	e2bgrpc.ObserveConnection(ctx, a.Connection, a.observeTarget)
	for _, conn := range a.createConns {
		// Only the state: these dial the main connection's address, which the channelz gauge already counts.
		e2bgrpc.ObserveConnectionState(ctx, conn, a.observeTarget+createObserveSuffix)
		// Connect now, not on the first create (the main one connects on the node's first ServiceInfo call).
		conn.Connect()
	}
}

func (a *GRPCClient) Close() error {
	var errs []error
	for _, conn := range append([]*grpc.ClientConn{a.Connection}, a.createConns...) {
		if err := conn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close Connection: %w", err))
		}
	}

	return errors.Join(errs...)
}
