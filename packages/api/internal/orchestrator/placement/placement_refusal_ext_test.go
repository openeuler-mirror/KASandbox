package placement

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/api/internal/api"
	"github.com/e2b-dev/infra/packages/api/internal/orchestrator/nodemanager"
)

// refusingClient refuses the first n creates with ResourceExhausted and counts
// every create.
func refusingClient(n int64, calls *atomic.Int64) *nodemanager.MockSandboxClientCustom {
	return &nodemanager.MockSandboxClientCustom{
		CreateFunc: func() error {
			if calls.Add(1) <= n {
				return status.Error(codes.ResourceExhausted, "not enough free huge pages on this node, please retry")
			}

			return nil
		},
	}
}

// firstNotExcluded chooses the first node the request does not skip, as an
// algorithm that ranks a refusing node first would.
func firstNotExcluded(nodes []*nodemanager.Node, seen *[]map[string]struct{}) stubAlgorithm {
	return stubAlgorithm{choose: func(excluded map[string]struct{}) (*nodemanager.Node, error) {
		snapshot := make(map[string]struct{}, len(excluded))
		for id := range excluded {
			snapshot[id] = struct{}{}
		}
		*seen = append(*seen, snapshot)
		for _, n := range nodes {
			if _, ok := excluded[n.ID]; !ok {
				return n, nil
			}
		}

		return nil, NoNodesAvailableError{}
	}}
}

// A node that refused is not chosen again by the same request while another
// node may still take it.
func TestPlaceSandbox_RefusedNodeIsSkippedForTheOthers(t *testing.T) {
	t.Parallel()

	var refusedCalls, okCalls atomic.Int64
	full := nodemanager.NewTestNode("node-full", api.NodeStatusReady, 0, 8)
	full.SetSandboxClient(refusingClient(1<<30, &refusedCalls))
	free := nodemanager.NewTestNode("node-free", api.NodeStatusReady, 0, 8)
	free.SetSandboxClient(refusingClient(0, &okCalls))
	nodes := []*nodemanager.Node{full, free}

	var seen []map[string]struct{}
	result, err := PlaceSandbox(t.Context(), firstNotExcluded(nodes, &seen), nodes, nil, testSbxRequest("sbx-refused"), CPURequirement{}, false, nil)
	require.NoError(t, err)
	assert.Equal(t, free, result.Node)
	assert.Equal(t, int64(1), refusedCalls.Load(), "the full node is asked once")
	require.Len(t, seen, 2)
	assert.Contains(t, seen[1], full.ID, "the second choice skips the node that refused")
}

// When every node has refused, the request waits a backoff before it asks
// them again, instead of asking the same node in a tight loop.
//
//nolint:paralleltest // replaces the backoff
func TestPlaceSandbox_AllRefusedBacksOffThenRetries(t *testing.T) {
	savedBase, savedMax := refusalBackoffBase, refusalBackoffMax
	refusalBackoffBase, refusalBackoffMax = 20*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { refusalBackoffBase, refusalBackoffMax = savedBase, savedMax })

	var calls atomic.Int64
	node := nodemanager.NewTestNode("node-only", api.NodeStatusReady, 0, 8)
	node.SetSandboxClient(refusingClient(3, &calls))
	nodes := []*nodemanager.Node{node}

	var seen []map[string]struct{}
	start := time.Now()
	result, err := PlaceSandbox(t.Context(), firstNotExcluded(nodes, &seen), nodes, nil, testSbxRequest("sbx-backoff"), CPURequirement{}, false, nil)
	took := time.Since(start)
	require.NoError(t, err)
	assert.Equal(t, node, result.Node)
	assert.Equal(t, int64(4), calls.Load(), "three refusals, then the create")
	// Waits of at least 10, 20 and 20 ms.
	assert.GreaterOrEqual(t, took, 50*time.Millisecond)
	for _, excluded := range seen {
		assert.NotContains(t, excluded, node.ID, "the node is chosen again after each backoff")
	}
}

// A request whose deadline comes during a backoff ends as a capacity failure.
func TestPlaceSandbox_DeadlineDuringBackoffIsCapacity(t *testing.T) {
	t.Parallel()

	var calls atomic.Int64
	node := nodemanager.NewTestNode("node-full", api.NodeStatusReady, 0, 8)
	node.SetSandboxClient(refusingClient(1<<30, &calls))
	nodes := []*nodemanager.Node{node}

	var seen []map[string]struct{}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err := PlaceSandbox(ctx, firstNotExcluded(nodes, &seen), nodes, nil, testSbxRequest("sbx-deadline"), CPURequirement{}, false, nil)

	var noNodesErr NoNodesAvailableError
	require.ErrorAs(t, err, &noNodesErr)
	assert.Less(t, calls.Load(), int64(20), "no tight loop on the refusing node")
}
