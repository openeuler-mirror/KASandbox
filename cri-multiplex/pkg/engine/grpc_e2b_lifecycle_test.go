package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cri-multiplex/pkg/envd/process"
	"github.com/cri-multiplex/pkg/orchestrator"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func newTestGRPCE2BEngine(client *fakeSandboxServiceClient) *grpcE2BEngine {
	return &grpcE2BEngine{
		orchestratorAddr:      "fake",
		orchestratorProxyAddr: "fake-proxy",
		nodeIP:                "192.0.2.10",
		hostPortOps:           defaultHostPortMappingOps(),
		client:                client,
		tracker:               newPodTracker(),
		imageCache:            make(map[string]*e2bImageMeta),
		streamingReqs:         make(map[string]*execStreamRequest),
		attachReqs:            make(map[string]*attachStreamRequest),
		hostPortManager:       NewHostPortManager(20000, 20010),
		repairPodNeighbor:     func(context.Context, string, string, string) (bool, error) { return false, nil },
	}
}

func e2bRunReq(uid string) *runtime.RunPodSandboxRequest {
	return &runtime.RunPodSandboxRequest{Config: &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{Name: "pod-a", Namespace: "ns-a", Uid: uid},
		Labels:   map[string]string{"app": "e2b"},
		Annotations: map[string]string{
			annTemplateID:      "tmpl-a",
			annBuildID:         "build-a",
			annTeamID:          "team-a",
			annEnvdAccessToken: "token-a",
		},
	}}
}

func TestGRPCE2BRunPodSandboxWithInjectedClientAndCNI(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.cniConfig.Enabled = true
	e.cniManager = &fakeCNIManager{addRecord: &CNIRecord{
		SandboxID: "uid-a",
		Network:   "calico",
		IfName:    "eth0",
		NetNSPath: "/var/run/netns/e2b-uid-a",
		PodIP:     "10.0.0.20",
		Gateway:   "10.0.0.1",
		DNS:       []string{"10.96.0.10"},
	}}

	resp, err := e.RunPodSandbox(context.Background(), e2bRunReq("uid-a"))
	if err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}
	if resp.PodSandboxId != "uid-a" {
		t.Fatalf("pod id = %q", resp.PodSandboxId)
	}
	if client.createCalls != 1 {
		t.Fatalf("create calls = %d, want 1", client.createCalls)
	}
	if client.lastCreate.Sandbox.RuntimeNetwork == nil || client.lastCreate.Sandbox.RuntimeNetwork.PodIp != "10.0.0.20" {
		t.Fatalf("runtime network mismatch: %+v", client.lastCreate.Sandbox.RuntimeNetwork)
	}
	pod, ok := e.tracker.Get("uid-a")
	if !ok || pod.podIP != "10.0.0.20" || !pod.cniEnabled || pod.envdAccessToken != "token-a" {
		t.Fatalf("tracker pod mismatch: %+v ok=%v", pod, ok)
	}
}

func TestGRPCE2BRunPodSandboxCNIRollbackOnCreateFailure(t *testing.T) {
	client := &fakeSandboxServiceClient{createErr: status.Error(codes.Internal, "create failed")}
	fakeCNI := &fakeCNIManager{}
	e := newTestGRPCE2BEngine(client)
	e.cniConfig.Enabled = true
	e.cniManager = fakeCNI

	if _, err := e.RunPodSandbox(context.Background(), e2bRunReq("uid-a")); status.Code(err) != codes.Internal {
		t.Fatalf("RunPodSandbox error code = %v, want Internal", status.Code(err))
	}
	if fakeCNI.addCalls != 1 || fakeCNI.delCalls != 1 {
		t.Fatalf("CNI calls = add:%d del:%d, want 1/1", fakeCNI.addCalls, fakeCNI.delCalls)
	}
	if _, ok := e.tracker.Get("uid-a"); ok {
		t.Fatal("tracker should not contain failed sandbox")
	}
}

func TestGRPCE2BPodAndContainerLifecycle(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("uid-a", &podInfo{
		sandboxID:       "uid-a",
		e2bSandboxID:    "e2buid",
		podUID:          "uid-a",
		name:            "pod-a",
		namespace:       "ns-a",
		labels:          map[string]string{"app": "e2b"},
		annotations:     map[string]string{annTemplateID: "tmpl-a"},
		createdAt:       time.Now(),
		state:           stateRunning,
		envdAccessToken: "token-a",
		podIP:           "10.0.0.20",
		cniEnabled:      true,
		cniRecord:       &CNIRecord{SandboxID: "uid-a", Network: "calico", NetNSPath: "/var/run/netns/e2b-uid-a", PodIP: "10.0.0.20"},
	})

	createResp, err := e.CreateContainer(context.Background(), &runtime.CreateContainerRequest{
		PodSandboxId: "uid-a",
		Config: &runtime.ContainerConfig{
			Metadata:    &runtime.ContainerMetadata{Name: "app"},
			Image:       &runtime.ImageSpec{Image: "e2b.dev/tmpl-a:build-a"},
			Command:     []string{"echo"},
			Args:        []string{"hello"},
			Labels:      map[string]string{"role": "test"},
			Annotations: map[string]string{"io.kubernetes.container.hash": "hash-a"},
			Stdin:       true,
			Tty:         true,
		},
	})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	if createResp.ContainerId != "uid-a-c" {
		t.Fatalf("container id = %q", createResp.ContainerId)
	}

	if _, err := e.StartContainer(context.Background(), &runtime.StartContainerRequest{ContainerId: "uid-a-c"}); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	statusResp, err := e.ContainerStatus(context.Background(), &runtime.ContainerStatusRequest{ContainerId: "uid-a-c"})
	if err != nil {
		t.Fatalf("ContainerStatus: %v", err)
	}
	if statusResp.Status.State != runtime.ContainerState_CONTAINER_RUNNING || statusResp.Status.Labels["io.kubernetes.container.hash"] != "hash-a" {
		t.Fatalf("container status mismatch: %+v", statusResp.Status)
	}

	podStatus, err := e.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "uid-a"})
	if err != nil {
		t.Fatalf("PodSandboxStatus: %v", err)
	}
	if podStatus.Status.Network.Ip != "10.0.0.20" || podStatus.Status.Annotations["e2b.dev/cni-enabled"] != "true" {
		t.Fatalf("pod status mismatch: %+v", podStatus.Status)
	}

	if _, err := e.StopContainer(context.Background(), &runtime.StopContainerRequest{ContainerId: "uid-a-c"}); err != nil {
		t.Fatalf("StopContainer: %v", err)
	}
	if _, err := e.RemoveContainer(context.Background(), &runtime.RemoveContainerRequest{ContainerId: "uid-a-c"}); err != nil {
		t.Fatalf("RemoveContainer: %v", err)
	}
	if _, err := e.ContainerStatus(context.Background(), &runtime.ContainerStatusRequest{ContainerId: "uid-a-c"}); status.Code(err) != codes.NotFound {
		t.Fatalf("removed container status code = %v, want NotFound", status.Code(err))
	}
}

func TestGRPCE2BHostPortMappingSetupAndCleanup(t *testing.T) {
	var setupCalls []PortMapping
	var cleanupCalls []PortMapping
	client := &fakeSandboxServiceClient{createResp: &orchestrator.SandboxCreateResponse{
		ClientId: "client-a",
		HostIp:   "172.16.0.2",
	}}
	e := newTestGRPCE2BEngine(client)
	e.hostPortOps = hostPortMappingOps{
		setupBatch: func(nodeIP string, mappings []PortMapping, sandboxIP string) error {
			if nodeIP != "192.0.2.10" || sandboxIP != "172.16.0.2" {
				t.Fatalf("unexpected setup endpoints nodeIP=%s sandboxIP=%s", nodeIP, sandboxIP)
			}
			setupCalls = append(setupCalls, mappings...)
			return nil
		},
		cleanup: func(nodeIP string, hostPort int, sandboxIP string, sandboxPort int) error {
			if nodeIP != "192.0.2.10" || sandboxIP != "172.16.0.2" {
				t.Fatalf("unexpected cleanup endpoints nodeIP=%s sandboxIP=%s", nodeIP, sandboxIP)
			}
			cleanupCalls = append(cleanupCalls, PortMapping{HostPort: hostPort, SandboxPort: sandboxPort})
			return nil
		},
	}
	req := e2bRunReq("uid-a")
	req.Config.Annotations[annExposePorts] = "49983,8080"

	if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}
	if len(setupCalls) != 2 {
		t.Fatalf("setup call count = %d, want 2: %+v", len(setupCalls), setupCalls)
	}
	pod, _ := e.tracker.Get("uid-a")
	if pod.hostPort == 0 || len(pod.portMappings) != 2 {
		t.Fatalf("pod hostport fields mismatch: hostPort=%d mappings=%+v", pod.hostPort, pod.portMappings)
	}

	statusResp, err := e.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "uid-a"})
	if err != nil {
		t.Fatalf("PodSandboxStatus: %v", err)
	}
	if statusResp.Status.Annotations["e2b.dev/host-port-49983"] == "" || statusResp.Status.Annotations["e2b.dev/access-url-8080"] == "" {
		t.Fatalf("hostport annotations missing: %+v", statusResp.Status.Annotations)
	}
	// 原生模式 Network.IP 返回节点 IP（slot HostIP 出节点不可路由，经 e2b.dev/host-ip 注解返回）
	if statusResp.Status.Network == nil || statusResp.Status.Network.Ip != "192.0.2.10" {
		t.Fatalf("native-mode Network.Ip = %+v, want node IP 192.0.2.10", statusResp.Status.Network)
	}
	if statusResp.Status.Annotations["e2b.dev/host-ip"] != "172.16.0.2" {
		t.Fatalf("host-ip annotation = %q, want 172.16.0.2", statusResp.Status.Annotations["e2b.dev/host-ip"])
	}

	if _, err := e.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "uid-a"}); err != nil {
		t.Fatalf("StopPodSandbox: %v", err)
	}
	if len(cleanupCalls) != 2 {
		t.Fatalf("cleanup call count = %d, want 2: %+v", len(cleanupCalls), cleanupCalls)
	}
	if pod.hostPort != 0 || len(pod.portMappings) != 0 {
		t.Fatalf("hostport fields should be cleared after stop: hostPort=%d mappings=%+v", pod.hostPort, pod.portMappings)
	}
}

func TestGRPCE2BRunPodSandboxMalformedExposePorts(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	fakeCNI := &fakeCNIManager{}
	e := newTestGRPCE2BEngine(client)
	e.cniConfig.Enabled = true
	e.cniManager = fakeCNI

	req := e2bRunReq("uid-a")
	req.Config.Annotations[annExposePorts] = "8080:80" // 写法②命中特权端口 → malformed

	if _, err := e.RunPodSandbox(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("RunPodSandbox error code = %v, want InvalidArgument", status.Code(err))
	}
	// fail-fast：不应触达 CNI / orchestrator
	if client.createCalls != 0 || fakeCNI.addCalls != 0 {
		t.Fatalf("malformed expose-ports must fail before CNI/orchestrator: create=%d cniAdd=%d", client.createCalls, fakeCNI.addCalls)
	}
}

func TestGRPCE2BRunPodSandboxHostPortAllocateFailureRollback(t *testing.T) {
	// 宿主机上真实占用一个端口，模拟写法②指定端口被其他进程占用（bindProbe 判定）
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	occupied := ln.Addr().(*net.TCPAddr).Port

	client := &fakeSandboxServiceClient{createResp: &orchestrator.SandboxCreateResponse{
		ClientId: "client-a",
		HostIp:   "172.16.0.2",
	}}
	fakeCNI := &fakeCNIManager{}
	e := newTestGRPCE2BEngine(client)
	e.cniConfig.Enabled = true
	e.cniManager = fakeCNI
	setupCalls := 0
	e.hostPortOps.setupBatch = func(string, []PortMapping, string) error { setupCalls++; return nil }

	req := e2bRunReq("uid-a")
	req.Config.Annotations[annExposePorts] = fmt.Sprintf("49983,8080:%d", occupied)

	if _, err := e.RunPodSandbox(context.Background(), req); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("RunPodSandbox error code = %v, want ResourceExhausted", status.Code(err))
	}
	// 回滚序列：销毁已建 VM（orchestrator Delete）+ CNI DEL；不安装任何 iptables 规则
	if client.createCalls != 1 || client.deleteCalls != 1 {
		t.Fatalf("orchestrator calls = create:%d delete:%d, want 1/1", client.createCalls, client.deleteCalls)
	}
	if client.lastDelete.SandboxId != client.lastCreate.Sandbox.SandboxId {
		t.Fatalf("rollback delete id = %q, want %q", client.lastDelete.SandboxId, client.lastCreate.Sandbox.SandboxId)
	}
	if fakeCNI.addCalls != 1 || fakeCNI.delCalls != 1 {
		t.Fatalf("CNI calls = add:%d del:%d, want 1/1", fakeCNI.addCalls, fakeCNI.delCalls)
	}
	if setupCalls != 0 {
		t.Fatalf("no iptables rules should be installed on allocation failure, setup calls = %d", setupCalls)
	}
	if _, ok := e.tracker.Get("uid-a"); ok {
		t.Fatal("tracker should not contain failed sandbox")
	}
	if len(e.hostPortManager.allocated) != 0 {
		t.Fatalf("hostport allocations should be rolled back, got %v", e.hostPortManager.allocated)
	}
}

func TestGRPCE2BRunPodSandboxExposePortsThreeForms(t *testing.T) {
	client := &fakeSandboxServiceClient{createResp: &orchestrator.SandboxCreateResponse{
		ClientId: "client-a",
		HostIp:   "172.16.0.2",
	}}
	e := newTestGRPCE2BEngine(client)
	e.hostPortManager.bindProbe = nil // 纯 map 判定，避免真实 bind 探测的环境依赖
	var batchMappings []PortMapping
	e.hostPortOps = hostPortMappingOps{
		setupBatch: func(nodeIP string, mappings []PortMapping, sandboxIP string) error {
			batchMappings = append(batchMappings, mappings...)
			return nil
		},
		cleanup: func(string, int, string, int) error { return nil },
	}

	req := e2bRunReq("uid-a")
	req.Config.Annotations[annExposePorts] = "8080,9090:45678,49983:38700-38702"

	if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}
	want := []PortMapping{
		{HostPort: 20000, SandboxPort: 8080},  // 写法①：池内首个空闲
		{HostPort: 45678, SandboxPort: 9090},  // 写法②：指定宿主端口（不受池范围约束）
		{HostPort: 38700, SandboxPort: 49983}, // 写法③：区间首个空闲
	}
	if len(batchMappings) != len(want) {
		t.Fatalf("batch mappings = %+v, want %+v", batchMappings, want)
	}
	for i := range want {
		if batchMappings[i] != want[i] {
			t.Fatalf("batch mappings[%d] = %+v, want %+v", i, batchMappings[i], want[i])
		}
	}
	pod, _ := e.tracker.Get("uid-a")
	if pod.hostPort != 38700 || len(pod.portMappings) != 3 {
		t.Fatalf("pod hostport fields mismatch: hostPort=%d mappings=%+v", pod.hostPort, pod.portMappings)
	}
	statusResp, err := e.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "uid-a"})
	if err != nil {
		t.Fatalf("PodSandboxStatus: %v", err)
	}
	anns := statusResp.Status.Annotations
	if anns["e2b.dev/host-port-9090"] != "45678" || anns["e2b.dev/access-url-49983"] != "http://192.0.2.10:38700" {
		t.Fatalf("hostport annotations mismatch: %+v", anns)
	}
	var hostPortAll map[string]int
	if err := json.Unmarshal([]byte(anns["e2b.dev/host-port"]), &hostPortAll); err != nil {
		t.Fatalf("e2b.dev/host-port should be a JSON map of all mappings: %q err=%v", anns["e2b.dev/host-port"], err)
	}
	wantAll := map[string]int{"8080": 20000, "9090": 45678, "49983": 38700}
	if !reflect.DeepEqual(hostPortAll, wantAll) {
		t.Fatalf("e2b.dev/host-port = %v, want %v", hostPortAll, wantAll)
	}
}

func TestGRPCE2BRunPodSandboxSetupFailureStillSucceeds(t *testing.T) {
	client := &fakeSandboxServiceClient{createResp: &orchestrator.SandboxCreateResponse{
		ClientId: "client-a",
		HostIp:   "172.16.0.2",
	}}
	e := newTestGRPCE2BEngine(client)
	e.hostPortOps = hostPortMappingOps{
		setupBatch: func(string, []PortMapping, string) error { return errors.New("iptables boom") },
		cleanup:    func(string, int, string, int) error { return nil },
	}

	req := e2bRunReq("uid-a")
	req.Config.Annotations[annExposePorts] = "8080"

	// 规则安装失败仅 WARNING 不阻断创建，映射照常登记
	if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("RunPodSandbox should succeed despite setup failure: %v", err)
	}
	pod, _ := e.tracker.Get("uid-a")
	if len(pod.portMappings) != 1 || pod.portMappings[0].SandboxPort != 8080 {
		t.Fatalf("pod mappings mismatch: %+v", pod.portMappings)
	}
}

func TestGRPCE2BListPodSandboxMarksMissingActiveSandboxNotReady(t *testing.T) {
	client := &fakeSandboxServiceClient{listResp: &orchestrator.SandboxListResponse{
		Sandboxes: []*orchestrator.RunningSandbox{{Config: &orchestrator.SandboxConfig{SandboxId: "active-e2b"}}},
	}}
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("active", &podInfo{sandboxID: "active", e2bSandboxID: "active-e2b", name: "active", createdAt: time.Now(), state: stateRunning})
	e.tracker.Add("missing", &podInfo{sandboxID: "missing", e2bSandboxID: "missing-e2b", name: "missing", createdAt: time.Now(), state: stateRunning})

	resp, err := e.ListPodSandbox(context.Background(), &runtime.ListPodSandboxRequest{})
	if err != nil {
		t.Fatalf("ListPodSandbox: %v", err)
	}
	states := map[string]runtime.PodSandboxState{}
	for _, item := range resp.Items {
		states[item.Id] = item.State
	}
	if states["active"] != runtime.PodSandboxState_SANDBOX_READY {
		t.Fatalf("active state = %v", states["active"])
	}
	if states["missing"] != runtime.PodSandboxState_SANDBOX_NOTREADY {
		t.Fatalf("missing state = %v", states["missing"])
	}
}

func TestGRPCE2BListPodSandboxRevealsHiddenWithDirectSelector(t *testing.T) {
	client := &fakeSandboxServiceClient{listResp: &orchestrator.SandboxListResponse{
		Sandboxes: []*orchestrator.RunningSandbox{
			{Config: &orchestrator.SandboxConfig{SandboxId: "visible-e2b"}},
			{Config: &orchestrator.SandboxConfig{SandboxId: "hidden-e2b"}},
		},
	}}
	e := newTestGRPCE2BEngine(client)
	e.hideLabelKey = "flux-sandbox.io/direct"
	e.hideLabelValue = "true"
	now := time.Now()
	e.tracker.Add("visible", &podInfo{
		sandboxID:    "visible",
		e2bSandboxID: "visible-e2b",
		name:         "visible",
		labels:       map[string]string{"flux-sandbox.io/runtime": "e2b"},
		createdAt:    now,
		state:        stateRunning,
	})
	e.tracker.Add("hidden", &podInfo{
		sandboxID:    "hidden",
		e2bSandboxID: "hidden-e2b",
		name:         "hidden",
		labels: map[string]string{
			"flux-sandbox.io/runtime": "e2b",
			"flux-sandbox.io/direct":  "true",
		},
		createdAt: now,
		state:     stateRunning,
	})

	resp, err := e.ListPodSandbox(context.Background(), &runtime.ListPodSandboxRequest{})
	if err != nil {
		t.Fatalf("ListPodSandbox without filter: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Id != "visible" {
		t.Fatalf("unfiltered ListPodSandbox = %+v, want only visible pod", resp.Items)
	}

	resp, err = e.ListPodSandbox(context.Background(), &runtime.ListPodSandboxRequest{
		Filter: &runtime.PodSandboxFilter{LabelSelector: map[string]string{"flux-sandbox.io/runtime": "e2b"}},
	})
	if err != nil {
		t.Fatalf("ListPodSandbox runtime filter: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Id != "visible" {
		t.Fatalf("runtime-filtered ListPodSandbox = %+v, want only visible pod", resp.Items)
	}

	resp, err = e.ListPodSandbox(context.Background(), &runtime.ListPodSandboxRequest{
		Filter: &runtime.PodSandboxFilter{LabelSelector: map[string]string{
			"flux-sandbox.io/runtime": "e2b",
			"flux-sandbox.io/direct":  "true",
		}},
	})
	if err != nil {
		t.Fatalf("ListPodSandbox direct filter: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Id != "hidden" {
		t.Fatalf("direct-filtered ListPodSandbox = %+v, want hidden pod", resp.Items)
	}
}

func TestGRPCE2BListContainersRevealsHiddenWithDirectSelector(t *testing.T) {
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.hideLabelKey = "flux-sandbox.io/direct"
	e.hideLabelValue = "true"
	e.tracker.Add("hidden", &podInfo{
		sandboxID:      "hidden",
		name:           "hidden",
		labels:         map[string]string{"flux-sandbox.io/direct": "true"},
		createdAt:      time.Now(),
		state:          stateRunning,
		containerName:  "app",
		containerState: containerStateRunning,
		containerLabels: map[string]string{
			"flux-sandbox.io/runtime": "e2b",
			"flux-sandbox.io/direct":  "true",
		},
		imageRef: "e2b.dev/tmpl:build",
	})

	resp, err := e.ListContainers(context.Background(), &runtime.ListContainersRequest{})
	if err != nil {
		t.Fatalf("ListContainers without filter: %v", err)
	}
	if len(resp.Containers) != 0 {
		t.Fatalf("unfiltered ListContainers = %+v, want hidden container omitted", resp.Containers)
	}

	resp, err = e.ListContainers(context.Background(), &runtime.ListContainersRequest{
		Filter: &runtime.ContainerFilter{LabelSelector: map[string]string{
			"flux-sandbox.io/runtime": "e2b",
			"flux-sandbox.io/direct":  "true",
		}},
	})
	if err != nil {
		t.Fatalf("ListContainers direct filter: %v", err)
	}
	if len(resp.Containers) != 1 || resp.Containers[0].PodSandboxId != "hidden" {
		t.Fatalf("direct-filtered ListContainers = %+v, want hidden container", resp.Containers)
	}
}

func TestGRPCE2BRemovePodSandboxDeletesOrchestratorAndCNI(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	fakeCNI := &fakeCNIManager{}
	e := newTestGRPCE2BEngine(client)
	e.cniConfig.Enabled = true
	e.cniManager = fakeCNI
	e.tracker.Add("uid-a", &podInfo{
		sandboxID:    "uid-a",
		e2bSandboxID: "e2buid",
		state:        stateRunning,
		cniEnabled:   true,
		cniRecord:    &CNIRecord{SandboxID: "uid-a", NetNSPath: "/var/run/netns/e2b-uid-a"},
	})

	if _, err := e.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "uid-a"}); err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}
	if client.deleteCalls != 1 || client.lastDelete.SandboxId != "e2buid" {
		t.Fatalf("delete mismatch: calls=%d req=%+v", client.deleteCalls, client.lastDelete)
	}
	if fakeCNI.delCalls != 1 {
		t.Fatalf("CNI del calls = %d, want 1", fakeCNI.delCalls)
	}
	if _, ok := e.tracker.Get("uid-a"); ok {
		t.Fatal("tracker should delete pod")
	}
}

func TestGRPCE2BImageCacheWithFakeOrchestrator(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	image := &runtime.ImageSpec{Image: "e2b.dev/tmpl-a:build-a"}

	pullResp, err := e.PullImage(context.Background(), &runtime.PullImageRequest{Image: image})
	if err != nil {
		t.Fatalf("PullImage: %v", err)
	}
	if client.buildsCalls != 0 {
		t.Fatalf("PullImage should not query cached builds, got %d calls", client.buildsCalls)
	}
	if pullResp.ImageRef != image.Image {
		t.Fatalf("image ref = %q", pullResp.ImageRef)
	}
	statusResp, err := e.ImageStatus(context.Background(), &runtime.ImageStatusRequest{Image: image})
	if err != nil {
		t.Fatalf("ImageStatus: %v", err)
	}
	if statusResp.Image == nil || statusResp.Image.Id != image.Image {
		t.Fatalf("image status mismatch: %+v", statusResp.Image)
	}
	listResp, err := e.ListImages(context.Background(), &runtime.ListImagesRequest{})
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	if len(listResp.Images) < 1 {
		t.Fatalf("expected image cache entry, got %+v", listResp.Images)
	}
	if _, err := e.RemoveImage(context.Background(), &runtime.RemoveImageRequest{Image: image}); err != nil {
		t.Fatalf("RemoveImage: %v", err)
	}
	statusResp, err = e.ImageStatus(context.Background(), &runtime.ImageStatusRequest{Image: image})
	if err != nil {
		t.Fatalf("ImageStatus after remove: %v", err)
	}
	if statusResp.Image != nil {
		t.Fatalf("removed image should not be present: %+v", statusResp.Image)
	}
}

func TestGRPCE2BExecAttachCreateStreamingTokens(t *testing.T) {
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.nodeIP = "127.0.0.1"
	e.tracker.Add("uid-a", &podInfo{sandboxID: "uid-a", state: stateRunning, envdAccessToken: "token-a"})
	t.Cleanup(func() {
		if e.streamingListener != nil {
			_ = e.streamingListener.Close()
		}
	})

	execResp, err := e.Exec(context.Background(), &runtime.ExecRequest{ContainerId: "uid-a-c", Cmd: []string{"echo", "hi"}, Stdout: true})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if !strings.Contains(execResp.Url, "/exec/") {
		t.Fatalf("exec URL = %q", execResp.Url)
	}
	e.streamingMu.RLock()
	if len(e.streamingReqs) != 1 {
		t.Fatalf("streaming req count = %d, want 1", len(e.streamingReqs))
	}
	e.streamingMu.RUnlock()

	attachResp, err := e.Attach(context.Background(), &runtime.AttachRequest{ContainerId: "uid-a-c", Stdin: true, Stdout: true})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if !strings.Contains(attachResp.Url, "/attach/") {
		t.Fatalf("attach URL = %q", attachResp.Url)
	}
	e.streamingMu.RLock()
	if len(e.attachReqs) != 1 {
		t.Fatalf("attach req count = %d, want 1", len(e.attachReqs))
	}
	e.streamingMu.RUnlock()
}

func TestGRPCE2BExecSyncWithMockEnvd(t *testing.T) {
	var responseBody bytes.Buffer
	for _, event := range []*process.ProcessEvent{
		{Event: &process.ProcessEvent_Start{Start: &process.ProcessEvent_StartEvent{Pid: 123}}},
		{Event: &process.ProcessEvent_Data{Data: &process.ProcessEvent_DataEvent{
			Output: &process.ProcessEvent_DataEvent_Stdout{Stdout: []byte("out")},
		}}},
		{Event: &process.ProcessEvent_Data{Data: &process.ProcessEvent_DataEvent{
			Output: &process.ProcessEvent_DataEvent_Stderr{Stderr: []byte("err")},
		}}},
		{Event: &process.ProcessEvent_End{End: &process.ProcessEvent_EndEvent{ExitCode: 7}}},
	} {
		payload, err := proto.Marshal(&process.StartResponse{Event: event})
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		if err := writeGRPCFrame(&responseBody, payload); err != nil {
			t.Fatalf("write frame: %v", err)
		}
	}

	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.tracker.Add("uid-a", &podInfo{sandboxID: "uid-a", state: stateRunning, envdAccessToken: "token-a"})
	e.envdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/process.Process/Start" || req.Header.Get("X-Access-Token") != "token-a" {
			t.Fatalf("unexpected envd request path=%s token=%s", req.URL.Path, req.Header.Get("X-Access-Token"))
		}
		return httpResponse(http.StatusOK, responseBody.Bytes()), nil
	})}

	resp, err := e.ExecSync(context.Background(), &runtime.ExecSyncRequest{ContainerId: "uid-a-c", Cmd: []string{"echo", "hi"}, Timeout: 1})
	if err != nil {
		t.Fatalf("ExecSync: %v", err)
	}
	if string(resp.Stdout) != "out" || string(resp.Stderr) != "err" || resp.ExitCode != 7 {
		t.Fatalf("ExecSync response mismatch: stdout=%q stderr=%q exit=%d", resp.Stdout, resp.Stderr, resp.ExitCode)
	}
}

func TestGRPCE2BExecSyncErrors(t *testing.T) {
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	if _, err := e.ExecSync(context.Background(), &runtime.ExecSyncRequest{ContainerId: "missing-c"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing sandbox code = %v", status.Code(err))
	}

	e.tracker.Add("stopped", &podInfo{sandboxID: "stopped", state: stateStopped})
	if _, err := e.ExecSync(context.Background(), &runtime.ExecSyncRequest{ContainerId: "stopped-c"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stopped sandbox code = %v", status.Code(err))
	}

	e.tracker.Add("running", &podInfo{sandboxID: "running", state: stateRunning})
	e.envdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := e.ExecSync(ctx, &runtime.ExecSyncRequest{ContainerId: "running-c", Timeout: 1}); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("envd timeout code = %v", status.Code(err))
	}
}

func TestGRPCE2BDoListRequestRawAndFramedResponses(t *testing.T) {
	rawPayload, err := proto.Marshal(&process.ListResponse{Processes: []*process.ProcessInfo{{Pid: 111}}})
	if err != nil {
		t.Fatalf("marshal raw ListResponse: %v", err)
	}
	var framed bytes.Buffer
	framedPayload, err := proto.Marshal(&process.ListResponse{Processes: []*process.ProcessInfo{{Pid: 222}}})
	if err != nil {
		t.Fatalf("marshal framed ListResponse: %v", err)
	}
	if err := writeGRPCFrame(&framed, framedPayload); err != nil {
		t.Fatalf("write framed ListResponse: %v", err)
	}

	for _, tc := range []struct {
		name string
		body []byte
		want uint32
	}{
		{name: "raw", body: rawPayload, want: 111},
		{name: "framed", body: framed.Bytes(), want: 222},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
			e.envdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/process.Process/List" || req.Header.Get("X-Access-Token") != "token-a" {
					t.Fatalf("unexpected List request path=%s token=%s", req.URL.Path, req.Header.Get("X-Access-Token"))
				}
				return httpResponse(http.StatusOK, tc.body), nil
			})}
			resp, err := e.doListRequest(context.Background(), "sandbox-a", "token-a")
			if err != nil {
				t.Fatalf("doListRequest: %v", err)
			}
			if len(resp.Processes) != 1 || resp.Processes[0].Pid != tc.want {
				t.Fatalf("processes = %+v, want pid %d", resp.Processes, tc.want)
			}
		})
	}
}

func TestGRPCE2BDoListRequestErrors(t *testing.T) {
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.envdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return httpResponse(http.StatusInternalServerError, []byte("boom")), nil
	})}
	if _, err := e.doListRequest(context.Background(), "sandbox-a", "token-a"); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected HTTP status error, got %v", err)
	}
}

func TestGRPCE2BSendInputToEnvd(t *testing.T) {
	var requests []*process.SendInputRequest
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.envdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/process.Process/SendInput" || req.Header.Get("X-Access-Token") != "token-a" {
			t.Fatalf("unexpected SendInput request path=%s token=%s", req.URL.Path, req.Header.Get("X-Access-Token"))
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var input process.SendInputRequest
		if err := proto.Unmarshal(body, &input); err != nil {
			t.Fatalf("unmarshal SendInputRequest: %v", err)
		}
		requests = append(requests, &input)
		return httpResponse(http.StatusOK, nil), nil
	})}

	e.sendInputToEnvd(context.Background(), "sandbox-a", 123, "token-a", []byte("stdin"), false)
	e.sendInputToEnvd(context.Background(), "sandbox-a", 123, "token-a", []byte("pty"), true)

	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if got := requests[0].Input.GetStdin(); string(got) != "stdin" {
		t.Fatalf("stdin payload = %q", got)
	}
	if got := requests[1].Input.GetPty(); string(got) != "pty" {
		t.Fatalf("pty payload = %q", got)
	}
	for i, req := range requests {
		if req.Process.GetPid() != 123 {
			t.Fatalf("request %d pid = %d, want 123", i, req.Process.GetPid())
		}
	}
}

func TestGRPCE2BRunPodSandboxSandboxIDAnnotation(t *testing.T) {
	for _, sandboxID := range []string{"mysandbox01", "my-sandbox-01"} {
		t.Run(sandboxID, func(t *testing.T) {
			client := &fakeSandboxServiceClient{}
			e := newTestGRPCE2BEngine(client)
			req := e2bRunReq("uid-sbx")
			req.Config.Annotations[annSandboxID] = sandboxID
			req.Config.Annotations[annExecutionID] = "exec-1"

			if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
				t.Fatalf("RunPodSandbox: %v", err)
			}
			if client.lastCreate == nil || client.lastCreate.Sandbox.SandboxId != sandboxID {
				t.Fatalf("create sandbox id = %+v", client.lastCreate)
			}
			pod, ok := e.tracker.Get("uid-sbx")
			if !ok || pod.e2bSandboxID != sandboxID {
				t.Fatalf("tracker pod mismatch: %+v ok=%v", pod, ok)
			}
			if pod.executionID != "exec-1" || pod.teamID != "team-a" {
				t.Fatalf("pod identity fields mismatch: %+v", pod)
			}
			if got, ok := e.tracker.GetByE2B(sandboxID); !ok || got.sandboxID != "uid-sbx" {
				t.Fatalf("reverse index mismatch: %+v ok=%v", got, ok)
			}
		})
	}
}

func TestGRPCE2BRunPodSandboxInvalidSandboxIDAnnotation(t *testing.T) {
	for _, bad := range []string{"Bad_ID", "with space", "UPPER", strings.Repeat("a", 65)} {
		client := &fakeSandboxServiceClient{}
		e := newTestGRPCE2BEngine(client)
		req := e2bRunReq("uid-bad")
		req.Config.Annotations[annSandboxID] = bad
		if _, err := e.RunPodSandbox(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("annotation %q: code = %v, want InvalidArgument", bad, status.Code(err))
		}
		if client.createCalls != 0 {
			t.Fatalf("annotation %q: create calls = %d, want 0", bad, client.createCalls)
		}
	}
}

func TestGRPCE2BRunPodSandboxIdempotentRetryConfirmedByOrchestrator(t *testing.T) {
	client := &fakeSandboxServiceClient{listResp: &orchestrator.SandboxListResponse{
		Sandboxes: []*orchestrator.RunningSandbox{{Config: &orchestrator.SandboxConfig{SandboxId: "e2b-uid-r"}}},
	}}
	e := newTestGRPCE2BEngine(client)
	// 即使是旧的 stopped/paused 记录，只要 orchestrator 侧存在也只能幂等返回，
	// 不允许再直接改成 running（§14.4）。
	for _, st := range []e2bState{stateRunning, stateStopped, statePaused} {
		e.tracker.Add("uid-r", &podInfo{sandboxID: "uid-r", e2bSandboxID: "e2b-uid-r", state: st, createdAt: time.Now()})
		resp, err := e.RunPodSandbox(context.Background(), e2bRunReq("uid-r"))
		if err != nil {
			t.Fatalf("state %v: RunPodSandbox: %v", st, err)
		}
		if resp.PodSandboxId != "uid-r" {
			t.Fatalf("state %v: pod id = %q", st, resp.PodSandboxId)
		}
		if client.createCalls != 0 {
			t.Fatalf("state %v: create calls = %d, want 0", st, client.createCalls)
		}
		pod, _ := e.tracker.Get("uid-r")
		if pod.state != st {
			t.Fatalf("state %v: pod state changed to %v", st, pod.state)
		}
	}
}

func TestGRPCE2BRunPodSandboxStaleRecordRecreate(t *testing.T) {
	client := &fakeSandboxServiceClient{listResp: &orchestrator.SandboxListResponse{}}
	fakeCNI := &fakeCNIManager{}
	e := newTestGRPCE2BEngine(client)
	e.cniConfig.Enabled = true
	e.cniManager = fakeCNI
	var hostPortCleaned int
	e.hostPortOps.cleanup = func(string, int, string, int) error {
		hostPortCleaned++
		return nil
	}
	e.tracker.Add("uid-s", &podInfo{
		sandboxID: "uid-s", e2bSandboxID: "e2b-uid-s", state: stateStopped, createdAt: time.Now(),
		hostIP:       "172.16.0.9",
		portMappings: []PortMapping{{HostPort: 20001, SandboxPort: 49983}},
		cniRecord:    &CNIRecord{SandboxID: "uid-s", NetNSPath: "/var/run/netns/e2b-uid-s"},
	})

	if _, err := e.RunPodSandbox(context.Background(), e2bRunReq("uid-s")); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}
	if client.createCalls != 1 {
		t.Fatalf("create calls = %d, want 1", client.createCalls)
	}
	if hostPortCleaned != 1 || fakeCNI.delCalls != 1 {
		t.Fatalf("stale cleanup = hostport:%d cni:%d, want 1/1", hostPortCleaned, fakeCNI.delCalls)
	}
	pod, ok := e.tracker.Get("uid-s")
	if !ok || pod.state != stateRunning {
		t.Fatalf("re-created pod mismatch: %+v ok=%v", pod, ok)
	}
}

func TestGRPCE2BRunPodSandboxInvalidEgressAnnotations(t *testing.T) {
	cases := map[string]map[string]string{
		"bad egress-mode":             {annEgressMode: "gateway"},
		"bad egress-profile":          {annEgressMode: "off", annEgressProfile: "unknown"},
		"egress-profile 仅支持 internal": {annEgressProfile: "personal"},
		"bad egress-mitm":             {annEgressMitm: "yes"},
		"upstream bad scheme":         {annEgressUpstream: "ftp://proxy:3128"},
		"upstream missing host":       {annEgressUpstream: "http://"},
		"upstream port range":         {annEgressUpstream: "http://proxy:99999"},
		"upstream non-numeric":        {annEgressUpstream: "http://proxy:abc"},
		"per-sandbox without mis":     {annEgressMode: "per-sandbox"},
	}
	for name, anns := range cases {
		t.Run(name, func(t *testing.T) {
			client := &fakeSandboxServiceClient{}
			fakeCNI := &fakeCNIManager{}
			e := newTestGRPCE2BEngine(client)
			e.cniConfig.Enabled = true
			e.cniManager = fakeCNI

			req := e2bRunReq("uid-a")
			for k, v := range anns {
				req.Config.Annotations[k] = v
			}

			if _, err := e.RunPodSandbox(context.Background(), req); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("RunPodSandbox error code = %v, want InvalidArgument (err=%v)", status.Code(err), err)
			}
			// fail-fast：不应触达 CNI / orchestrator
			if client.createCalls != 0 || fakeCNI.addCalls != 0 {
				t.Fatalf("invalid egress annotations must fail before CNI/orchestrator: create=%d cniAdd=%d", client.createCalls, fakeCNI.addCalls)
			}
		})
	}
}

func TestGRPCE2BRunPodSandboxValidEgressAnnotations(t *testing.T) {
	cases := map[string]map[string]string{
		"full per-sandbox with credentialed upstream": {
			annEgressMode:     "per-sandbox",
			annSandboxMIS:     "mis-001",
			annEgressProfile:  "internal",
			annEgressMitm:     "true",
			annEgressUpstream: "http://user:pass@proxy.internal:3128",
		},
		"explicit off without mis": {annEgressMode: "off"},
		"upstream off":             {annEgressUpstream: "off"},
		"upstream https no port":   {annEgressUpstream: "https://proxy.internal"},
	}
	i := 0
	for name, anns := range cases {
		t.Run(name, func(t *testing.T) {
			client := &fakeSandboxServiceClient{}
			fakeCNI := &fakeCNIManager{}
			e := newTestGRPCE2BEngine(client)
			e.cniConfig.Enabled = true
			e.cniManager = fakeCNI

			req := e2bRunReq(fmt.Sprintf("uid-valid-%d", i))
			i++
			for k, v := range anns {
				req.Config.Annotations[k] = v
			}

			if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
				t.Fatalf("RunPodSandbox: %v", err)
			}
			if client.createCalls != 1 {
				t.Fatalf("create calls = %d, want 1", client.createCalls)
			}
			md := client.lastCreate.Sandbox.Metadata
			for k, v := range anns {
				if md[k] != v {
					t.Fatalf("orchestrator metadata[%s] = %q, want %q (metadata=%v)", k, md[k], v, md)
				}
			}
		})
	}
}

// Pause 之后不等旧 Pod 删完就用同一个 e2b sandbox ID 建 Resume Pod：kubelet 对旧 CRI ID
// 晚到的 Stop/Remove 不能删掉 orchestrator 里已属于 Resume Pod 的沙箱，也不能带走反查。
func TestGRPCE2BStaleStopRemoveKeepsResumedSandbox(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("uid-old", &podInfo{
		sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused,
		createdAt: time.Now().Add(-time.Minute),
	})
	req := e2bRunReq("uid-new")
	req.Config.Annotations[annSandboxID] = "sbx-resume"
	if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	if _, err := e.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "uid-old"}); err != nil {
		t.Fatalf("StopPodSandbox old: %v", err)
	}
	if _, err := e.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "uid-old"}); err != nil {
		t.Fatalf("RemovePodSandbox old: %v", err)
	}
	if client.deleteCalls != 0 {
		t.Fatalf("orchestrator delete calls = %d (last %+v), want 0: the sandbox belongs to the resume pod", client.deleteCalls, client.lastDelete)
	}
	if _, ok := e.tracker.Get("uid-old"); ok {
		t.Fatal("old pod should be removed from tracker")
	}
	if got, ok := e.tracker.GetByE2B("sbx-resume"); !ok || got.sandboxID != "uid-new" {
		t.Fatalf("reverse index = (%+v, %v), want uid-new", got, ok)
	}

	// Resume Pod 自己的 Stop 照常删除沙箱
	if _, err := e.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "uid-new"}); err != nil {
		t.Fatalf("StopPodSandbox new: %v", err)
	}
	if client.deleteCalls != 1 || client.lastDelete.SandboxId != "sbx-resume" {
		t.Fatalf("delete after stopping the resume pod: calls=%d req=%+v", client.deleteCalls, client.lastDelete)
	}
}

// Resume Pod 还在创建（记录尚未加入跟踪器）时，旧 Pod 的 Stop 同样不能按 e2b sandbox ID 删沙箱。
func TestGRPCE2BStaleStopDuringResumeCreation(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("uid-old", &podInfo{sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused})
	release := e.tracker.ReserveE2B("sbx-resume", "uid-new")

	if _, err := e.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "uid-old"}); err != nil {
		t.Fatalf("StopPodSandbox old: %v", err)
	}
	if client.deleteCalls != 0 {
		t.Fatalf("orchestrator delete calls = %d, want 0 while the resume pod is being created", client.deleteCalls)
	}
	release()
}
