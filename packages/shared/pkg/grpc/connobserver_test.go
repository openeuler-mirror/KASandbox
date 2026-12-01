package grpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestObserveConnectionStateKeepsChannelzLabel(t *testing.T) {
	t.Parallel()

	const target = "passthrough:///observe-connection-state-test:5008"

	newConn := func() *grpc.ClientConn {
		conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		return conn
	}

	mainConn, extra := newConn(), newConn()
	ObserveConnection(t.Context(), mainConn, "observe-test")
	ObserveConnectionState(t.Context(), extra, "observe-test-create")

	label, ok := channelzState.lookupRegisteredClientType(normalizeChannelzTarget(target))
	require.True(t, ok)
	assert.Equal(t, "observe-test", label)

	// The gauge counts the extra connection under the main connection's label.
	client, closeFn, err := createInProcessChannelzClient()
	require.NoError(t, err)
	t.Cleanup(closeFn)

	state := newChannelzState()
	state.registerTargetClientType(normalizeChannelzTarget(target), label)
	sampleChannelzConnections(t.Context(), client, state)

	c := state.counts[label]
	assert.Equal(t, int64(2), c.idle+c.connecting+c.ready+c.transientFailure+c.shutdown+c.unknown)
}
