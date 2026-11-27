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
)

// createConnsExt is embedded in GRPCClient. Sandbox creates are spread over
// these clients; see SandboxForCreate.
type createConnsExt struct {
	createConns   []*grpc.ClientConn
	createClients []orchestratorgrpc.SandboxServiceClient
	createNext    atomic.Uint32
}

// initCreateConnections observes and connects the extra create connections.
func (a *GRPCClient) initCreateConnections(ctx context.Context) {
	for _, conn := range a.createConns {
		// The extra connections dial the same address as the main one, so the
		// channelz gauge already counts them under observeTarget.
		e2bgrpc.ObserveConnectionState(ctx, conn, a.observeTarget+createObserveSuffix)
		// The main connection is connected by the node's first ServiceInfo
		// call; connect these now too instead of on their first create.
		conn.Connect()
	}
}

// closeCreateConnections closes the extra create connections and joins their
// errors to *errp, the error Close returns.
func (a *GRPCClient) closeCreateConnections(errp *error) {
	errs := []error{*errp}
	for _, conn := range a.createConns {
		if err := conn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close Connection: %w", err))
		}
	}
	*errp = errors.Join(errs...)
}

// WithCreateConnections adds connections that, together with the main one, carry
// the sandbox creates.
func (a *GRPCClient) WithCreateConnections(conns ...*grpc.ClientConn) *GRPCClient {
	a.createConns = conns
	a.createClients = []orchestratorgrpc.SandboxServiceClient{a.Sandbox}
	for _, conn := range conns {
		a.createClients = append(a.createClients, orchestratorgrpc.NewSandboxServiceClient(conn))
	}

	return a
}

// SandboxForCreate returns the sandbox client for the next create. On one HTTP/2
// connection every request is framed by a single writer goroutine on the client
// and parsed by a single reader goroutine on the server, so a burst of creates
// queues there; round-robin over a few connections lets both sides work on them
// in parallel.
func (a *GRPCClient) SandboxForCreate() orchestratorgrpc.SandboxServiceClient {
	if len(a.createClients) == 0 {
		return a.Sandbox
	}

	i := int(a.createNext.Add(1) % uint32(len(a.createClients)))
	// createClients[0] is the main connection, which node status already
	// checks: a node whose main connection is failing gets no creates. Apply
	// the same rule to each extra connection by sending its turn over the main
	// one. A create on a connection in TRANSIENT_FAILURE or SHUTDOWN would
	// fail with Unavailable without being sent, and placement would then
	// exclude the node. IDLE is not skipped: a create on an idle connection
	// waits for it to connect.
	if i > 0 {
		switch a.createConns[i-1].GetState() {
		case connectivity.TransientFailure, connectivity.Shutdown:
			return a.Sandbox
		}
	}

	return a.createClients[i]
}

// createObserveSuffix is appended to the observe target of the extra create
// connections, so their state durations can be told from the main connection's.
const createObserveSuffix = "-create"
