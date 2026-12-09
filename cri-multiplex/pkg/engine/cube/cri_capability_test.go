package cube

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-multiplex/pkg/engine"
)

func TestUnsupportedCRIMethodsDoNotFakeSuccess(t *testing.T) {
	store, err := engine.NewJSONStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	eng := newEngine(Config{
		Enabled:     true,
		CubeletAddr: "127.0.0.1:9999",
		NodeName:    "node-a",
		Timeout:     time.Second,
		StateStore:  store,
	}, &fakeClient{})
	attachStubEnvd(t, eng)
	t.Cleanup(func() { _ = eng.Close() })

	pod, err := eng.RunPodSandbox(context.Background(), podRequest())
	if err != nil {
		t.Fatal(err)
	}
	created, err := eng.CreateContainer(context.Background(), &runtime.CreateContainerRequest{
		PodSandboxId: pod.PodSandboxId,
		Config: &runtime.ContainerConfig{
			Metadata: &runtime.ContainerMetadata{Name: "main"},
			Image:    &runtime.ImageSpec{Image: "cube.dev/ignored"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctrID := created.ContainerId

	if _, err := eng.UpdateContainerResources(context.Background(), &runtime.UpdateContainerResourcesRequest{ContainerId: ctrID}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("UpdateContainerResources code = %v, want Unimplemented", status.Code(err))
	}
	if _, err := eng.ReopenContainerLog(context.Background(), &runtime.ReopenContainerLogRequest{ContainerId: ctrID}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("ReopenContainerLog code = %v, want Unimplemented", status.Code(err))
	}

	stats, err := eng.ContainerStats(context.Background(), &runtime.ContainerStatsRequest{ContainerId: ctrID})
	if err != nil {
		t.Fatalf("ContainerStats: %v", err)
	}
	if stats.GetStats() != nil {
		t.Fatalf("ContainerStats must be empty, got %+v", stats.GetStats())
	}
	list, err := eng.ListContainerStats(context.Background(), &runtime.ListContainerStatsRequest{})
	if err != nil {
		t.Fatalf("ListContainerStats: %v", err)
	}
	if len(list.GetStats()) != 0 {
		t.Fatalf("ListContainerStats must be empty, got %+v", list.GetStats())
	}
}
