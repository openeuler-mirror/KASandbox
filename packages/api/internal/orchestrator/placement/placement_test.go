package placement

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/api/internal/api"
	"github.com/e2b-dev/infra/packages/api/internal/orchestrator/nodemanager"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

type mockAlgorithm struct {
	mock.Mock
}

func (m *mockAlgorithm) chooseNode(ctx context.Context, nodes []*nodemanager.Node, nodesExcluded map[string]struct{}, requested nodemanager.SandboxResources, cpu CPURequirement, features FeatureRequirement, filterByLabels bool, requiredLabels []string) (*nodemanager.Node, error) {
	args := m.Called(ctx, nodes, nodesExcluded, requested, cpu, features, filterByLabels, requiredLabels)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}

	return args.Get(0).(*nodemanager.Node), args.Error(1)
}

func TestPlaceSandbox_SuccessfulPlacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create test nodes
	node1 := nodemanager.NewTestNode("node1", api.NodeStatusReady, 3, 4)
	node2 := nodemanager.NewTestNode("node2", api.NodeStatusReady, 5, 4)
	node3 := nodemanager.NewTestNode("node3", api.NodeStatusReady, 7, 4)
	nodes := []*nodemanager.Node{node1, node2, node3}

	// Create a mock algorithm that returns node2
	algorithm := &mockAlgorithm{}
	algorithm.On("chooseNode", mock.Anything, nodes, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(node2, nil)

	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	resultNode, err := PlaceSandbox(ctx, algorithm, nodes, nil, sbxRequest, CPURequirement{}, false, nil)

	require.NoError(t, err)
	assert.NotNil(t, resultNode.Node)
	assert.Equal(t, node2, resultNode.Node)
	algorithm.AssertExpectations(t)
}

func TestPlaceSandbox_WithPreferredNode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create test nodes
	node1 := nodemanager.NewTestNode("node1", api.NodeStatusReady, 3, 4)
	node2 := nodemanager.NewTestNode("node2", api.NodeStatusReady, 5, 4)
	node3 := nodemanager.NewTestNode("node3", api.NodeStatusReady, 7, 4)
	nodes := []*nodemanager.Node{node1, node2, node3}

	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	// Test without preferred node - algorithm should be called
	algorithm := &mockAlgorithm{}
	algorithm.On("chooseNode", mock.Anything, nodes, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(node1, nil).Once()

	resultNode, err := PlaceSandbox(ctx, algorithm, nodes, nil, sbxRequest, CPURequirement{}, false, nil)
	require.NoError(t, err)
	assert.NotNil(t, resultNode.Node)
	assert.Equal(t, node1, resultNode.Node)
	algorithm.AssertExpectations(t)

	// Test with preferred node - should use the preferred node directly without calling algorithm
	resultNode, err = PlaceSandbox(ctx, algorithm, nodes, node2, sbxRequest, CPURequirement{}, false, nil)
	require.NoError(t, err)
	assert.NotNil(t, resultNode.Node)
	assert.Equal(t, node2, resultNode.Node)
	// Algorithm should not be called when preferred node is provided
	algorithm.AssertNotCalled(t, "chooseNode")
}

func TestPlaceSandbox_ContextTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 1*time.Millisecond)
	defer cancel()

	algorithm := &mockAlgorithm{}
	algorithm.On("chooseNode", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ mock.Arguments) {
			// Simulate slow node selection
			time.Sleep(10 * time.Millisecond)
		}).
		Return(nil, errors.New("timeout"))

	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	resultNode, err := PlaceSandbox(ctx, algorithm, []*nodemanager.Node{
		nodemanager.NewTestNode("node1", api.NodeStatusReady, 3, 4),
	}, nil, sbxRequest, CPURequirement{}, false, nil)

	require.Error(t, err)
	assert.Nil(t, resultNode.Node)
	// The error could be either "timeout" from the algorithm or "request timed out" from ctx.Done()
	assert.True(t, err.Error() == "timeout" || strings.Contains(err.Error(), "request timed out"))
}

func TestPlaceSandbox_NoNodes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	algorithm := &mockAlgorithm{}
	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	resultNode, err := PlaceSandbox(ctx, algorithm, []*nodemanager.Node{}, nil, sbxRequest, CPURequirement{}, false, nil)

	require.Error(t, err)
	assert.Nil(t, resultNode.Node)
	assert.Contains(t, err.Error(), "no nodes available")
}

func TestPlaceSandbox_AllNodesExcluded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	algorithm := &mockAlgorithm{}
	algorithm.On("chooseNode", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("no nodes available"))

	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	resultNode, err := PlaceSandbox(ctx, algorithm, []*nodemanager.Node{
		nodemanager.NewTestNode("node1", api.NodeStatusReady, 3, 4),
	}, nil, sbxRequest, CPURequirement{}, false, nil)

	require.Error(t, err)
	assert.Nil(t, resultNode.Node)
	assert.Contains(t, err.Error(), "no nodes available")
	algorithm.AssertExpectations(t)
}

func TestPlaceSandbox_ResourceExhausted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create test nodes - node1 will return ResourceExhausted, node2 will succeed
	node1 := nodemanager.NewTestNode("node1", api.NodeStatusReady, 3, 4,
		nodemanager.WithSandboxCreateError(status.Error(codes.ResourceExhausted, "node exhausted")))
	node2 := nodemanager.NewTestNode("node2", api.NodeStatusReady, 5, 4)
	nodes := []*nodemanager.Node{node1, node2}

	// Algorithm should be called twice - first returns node1 (exhausted), then node2 (succeeds)
	algorithm := &mockAlgorithm{}
	algorithm.On("chooseNode", mock.Anything, nodes, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(node1, nil).Once()
	algorithm.On("chooseNode", mock.Anything, nodes, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(node2, nil).Once()

	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	resultNode, err := PlaceSandbox(ctx, algorithm, nodes, nil, sbxRequest, CPURequirement{}, false, nil)

	require.NoError(t, err)
	assert.NotNil(t, resultNode.Node)
	assert.Equal(t, node2, resultNode.Node, "should succeed on node2 after node1 was exhausted")
	algorithm.AssertExpectations(t)

	// A ResourceExhausted node is skipped only until every node left has
	// refused, not excluded for good (see refusalRound in placement.go)
	algorithm.AssertNumberOfCalls(t, "chooseNode", 2)
}

func TestPlaceSandbox_TriggersOptimisticUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create a node and record the initial allocated CPU
	node1 := nodemanager.NewTestNode("node1", api.NodeStatusReady, 0, 4)
	initialCpuAllocated := node1.Metrics().CpuAllocated

	nodes := []*nodemanager.Node{node1}

	// Mock algorithm directly returns node1
	algorithm := &mockAlgorithm{}
	algorithm.On("chooseNode", mock.Anything, nodes, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(node1, nil)

	// Request 2 vCPUs
	sbxRequest := &orchestrator.SandboxCreateRequest{
		Sandbox: &orchestrator.SandboxConfig{
			SandboxId: "test-optimistic-sandbox",
			Vcpu:      2,
			RamMb:     1024,
		},
	}

	resultNode, err := PlaceSandbox(ctx, algorithm, nodes, nil, sbxRequest, CPURequirement{}, false, nil)

	require.NoError(t, err)
	assert.NotNil(t, resultNode.Node)

	// Verify: After successful placement, the node's CpuAllocated should be increased by 2 from the base
	updatedCpuAllocated := resultNode.Node.Metrics().CpuAllocated
	assert.Equal(t, initialCpuAllocated+2, updatedCpuAllocated, "Node metrics should be optimistically updated after placement")
}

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
