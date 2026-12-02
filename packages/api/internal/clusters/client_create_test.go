package clusters

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

func newIdleConn(t *testing.T) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///orchestrator", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	return conn
}

func newFailingConn(t *testing.T) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///orchestrator",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}),
	)
	require.NoError(t, err)

	return conn
}

func waitForState(t *testing.T, conn *grpc.ClientConn, want connectivity.State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for state := conn.GetState(); state != want; state = conn.GetState() {
		require.Truef(t, conn.WaitForStateChange(ctx, state), "connection stuck in %s, want %s", state, want)
	}
}

// Creates go round-robin over the main connection and the create ones; the turn of one that is failing or shut down
// goes to the main one.
func TestSandboxForCreate(t *testing.T) {
	t.Parallel()
	single := NewGRPCClient(newIdleConn(t), "test")
	assert.Same(t, single.Sandbox, single.SandboxForCreate())
	require.NoError(t, single.Close())
	idle, failing, closed := newIdleConn(t), newFailingConn(t), newIdleConn(t)
	c := NewGRPCClient(newIdleConn(t), "test").WithCreateConnections(idle, failing, closed)
	failing.Connect()
	waitForState(t, failing, connectivity.TransientFailure)
	require.NoError(t, closed.Close())
	require.Equal(t, connectivity.Idle, idle.GetState())
	seen := map[any]int{}
	for range 8 {
		seen[c.SandboxForCreate()]++
	}
	assert.Equal(t, map[any]int{c.Sandbox: 6, c.createClients[1]: 2}, seen)
	require.NoError(t, c.Connection.Close())
	require.NoError(t, idle.Close())
	require.NoError(t, failing.Close())
}

func TestInitConnectsCreateConnections(t *testing.T) {
	t.Parallel()
	mainConn := newFailingConn(t)
	extra := []*grpc.ClientConn{newFailingConn(t), newFailingConn(t)}
	c := NewGRPCClient(mainConn, "test").WithCreateConnections(extra...)
	for _, conn := range extra {
		require.Equal(t, connectivity.Idle, conn.GetState())
	}
	c.Init(t.Context())
	for _, conn := range extra {
		waitForState(t, conn, connectivity.TransientFailure)
	}
	assert.Equal(t, connectivity.Idle, mainConn.GetState())
	require.NoError(t, c.Close())
}
