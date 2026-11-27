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

func TestSandboxForCreateRoundRobin(t *testing.T) {
	t.Parallel()

	newConn := func() *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///orchestrator", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)

		return conn
	}

	single := NewGRPCClient(newConn(), "test")
	assert.Same(t, single.Sandbox, single.SandboxForCreate())
	require.NoError(t, single.Close())

	c := NewGRPCClient(newConn(), "test").WithCreateConnections(newConn(), newConn())
	seen := map[any]int{}
	for range 6 {
		seen[c.SandboxForCreate()]++
	}
	assert.Len(t, seen, 3)
	for _, n := range seen {
		assert.Equal(t, 2, n)
	}
	require.NoError(t, c.Close())
}

// newFailingConn returns a connection whose every dial attempt fails.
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

func TestSandboxForCreateSkipsFailingConnections(t *testing.T) {
	t.Parallel()

	newConn := func() *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///orchestrator", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)

		return conn
	}

	idle := newConn()
	failing := newFailingConn(t)
	closed := newConn()
	c := NewGRPCClient(newConn(), "test").WithCreateConnections(idle, failing, closed)

	failing.Connect()
	waitForState(t, failing, connectivity.TransientFailure)
	require.NoError(t, closed.Close())
	require.Equal(t, connectivity.Idle, idle.GetState())

	// In every round of four turns the idle connection keeps its turn and the
	// turns of the failing and the closed connection go to the main one.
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

	// Each extra connection leaves IDLE without a create being sent on it.
	for _, conn := range extra {
		waitForState(t, conn, connectivity.TransientFailure)
	}
	// The main connection is left to the node's first ServiceInfo call.
	assert.Equal(t, connectivity.Idle, mainConn.GetState())

	require.NoError(t, c.Close())
}
