package nodemanager

import (
	"fmt"

	"google.golang.org/grpc"

	"github.com/e2b-dev/infra/packages/api/internal/clusters"
)

// createConnections is the number of connections that carry sandbox creates to a
// node, the main one included (see clusters.GRPCClient.SandboxForCreate).
const createConnections = 4

// newGRPCClient wraps conn and dials the other create connections to host with
// the same options. On an error every connection is closed, conn included.
func newGRPCClient(host string, conn *grpc.ClientConn, opts []grpc.DialOption) (*clusters.GRPCClient, error) {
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
