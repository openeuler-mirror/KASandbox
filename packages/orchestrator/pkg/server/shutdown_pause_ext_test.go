package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/service"
	orchestratorinfo "github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator-info"
)

// A node that drains or shuts down makes every Pause wait for its upload and
// starts no harvest; a healthy one keeps the flag's choice.
func TestNodeLeavingMakesPausesWaitForTheirUpload(t *testing.T) {
	t.Parallel()

	s := &Server{info: &service.ServiceInfo{}}
	require.False(t, s.nodeLeaving())

	s.info.SetStatus(context.Background(), orchestratorinfo.ServiceInfoStatus_Draining)
	require.True(t, s.nodeLeaving())
	require.True(t, s.pauseWaitsForUpload(context.Background()))

	s = &Server{info: &service.ServiceInfo{}}
	s.info.SetStatus(context.Background(), orchestratorinfo.ServiceInfoStatus_ShuttingDown)
	require.True(t, s.nodeLeaving())
}

// The shutdown names the builds whose upload has not ended.
//
//nolint:paralleltest // shares the package's upload tracking
func TestPendingUploadsNameTheBuildsLeftBehind(t *testing.T) {
	a := trackUpload("build-pending-a")
	b := trackUpload("build-pending-b")
	again := trackUpload("build-pending-a")

	require.Subset(t, pendingUploads(), []string{"build-pending-a", "build-pending-b"})
	a()
	a()
	require.Contains(t, pendingUploads(), "build-pending-a", "one of its two uploads still runs")
	again()
	b()
	require.NotContains(t, pendingUploads(), "build-pending-a")
	require.NotContains(t, pendingUploads(), "build-pending-b")
}
