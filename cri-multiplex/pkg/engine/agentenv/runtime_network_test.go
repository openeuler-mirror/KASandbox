package agentenv

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	runtimeapi "github.com/cri-multiplex/pkg/agentenv/runtime/v1"
	"github.com/cri-multiplex/pkg/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func newRuntimeNetworkTestEngine(t *testing.T) (*Engine, *fakeLifecycle, *fakeAdmin, string) {
	t.Helper()
	const nativeID = "019a0000-0000-7000-8000-000000000301"
	lifecycle := &fakeLifecycle{
		create: func(_ context.Context, req *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			if req.GetSpec().GetRuntimeNetwork() != nil {
				t.Fatal("原生网络不应传外部 CNI netns")
			}
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{NativeSandboxId: nativeID, Phase: runtimeapi.SandboxPhase_RUNNING}}, nil
		},
		get: func(context.Context, *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
			return &runtimeapi.SandboxInfo{NativeSandboxId: nativeID, Phase: runtimeapi.SandboxPhase_RUNNING}, nil
		},
	}
	e, _ := newCRITestEngine(t, lifecycle)
	path := filepath.Join(t.TempDir(), "runtime-netns")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	admin := &fakeAdmin{getRuntime: func(_ context.Context, req *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		return &runtimeapi.SandboxRuntimeInfo{NativeSandboxId: req.GetNativeSandboxId(), Phase: runtimeapi.SandboxPhase_RUNNING, NetnsPath: path, Network: map[string]string{"mode": runtimeManagedNetworkMode, "pod_ip": "10.11.0.9"}}, nil
	}}
	e.admin = admin
	return e, lifecycle, admin, path
}

func TestRuntimeManagedCreateUsesNetworkFromResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		managed  bool
		phase    runtimeapi.SandboxPhase
		mode     string
		ip       string
		badNetNS bool
		want     codes.Code
	}{
		{name: "direct", phase: runtimeapi.SandboxPhase_RUNNING, mode: runtimeManagedNetworkMode, ip: "10.11.0.9", want: codes.OK},
		{name: "kubelet", managed: true, phase: runtimeapi.SandboxPhase_RUNNING, mode: runtimeManagedNetworkMode, ip: "10.11.0.9", want: codes.OK},
		{name: "paused", phase: runtimeapi.SandboxPhase_PAUSED, mode: runtimeManagedNetworkMode, ip: "10.11.0.9", want: codes.FailedPrecondition},
		{name: "external", phase: runtimeapi.SandboxPhase_RUNNING, mode: "cni-external-netns", ip: "10.11.0.9", want: codes.FailedPrecondition},
		{name: "link-local", phase: runtimeapi.SandboxPhase_RUNNING, mode: runtimeManagedNetworkMode, ip: "169.254.0.21", want: codes.FailedPrecondition},
		{name: "relative-netns", phase: runtimeapi.SandboxPhase_RUNNING, mode: runtimeManagedNetworkMode, ip: "10.11.0.9", badNetNS: true, want: codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, lifecycle, admin, path := newRuntimeNetworkTestEngine(t)
			defer e.Close()
			create := lifecycle.create
			lifecycle.create = func(ctx context.Context, request *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
				response, err := create(ctx, request)
				response.Sandbox.Phase = tc.phase
				netns := path
				if tc.badNetNS {
					netns = "relative/netns"
				}
				response.Network = &runtimeapi.SandboxLiveNetwork{Mode: tc.mode, PodIp: tc.ip, NetnsPath: netns}
				return response, err
			}
			admin.getRuntime = func(context.Context, *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
				t.Fatal("有网络字段的创建响应不应触发 GetRuntime")
				return nil, nil
			}
			deletes := 0
			lifecycle.delete = func(_ context.Context, request *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
				deletes++
				return successfulDeleteOperation(request), nil
			}
			req := criRunRequest(map[string]string{annTemplate: "template"})
			if tc.managed {
				req.Config.LogDirectory = "/var/log/pods/default_pod-1_cri-1"
			}
			result, err := e.RunPodSandbox(context.Background(), req)
			if status.Code(err) != tc.want {
				t.Fatalf("RunPodSandbox = %v", err)
			}
			if tc.want != codes.OK {
				if deletes != 1 || len(e.listPods()) != 0 {
					t.Fatalf("无效网络信息应回收创建的 VM，deletes=%d", deletes)
				}
				return
			}
			record, ok := e.getPod(result.GetPodSandboxId())
			if !ok || record.State != criStateReady || record.RuntimeNetwork == nil ||
				record.RuntimeNetwork.PodIP != tc.ip || record.RuntimeNetwork.NetNSPath != path || deletes != 0 {
				t.Fatalf("创建后未正确保存网络状态，record=%+v deletes=%d", record, deletes)
			}
		})
	}
}

func TestRuntimeManagedCreateResponseRestoresMissingNetwork(t *testing.T) {
	e, lifecycle, admin, path := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	ctx := context.Background()
	req := criRunRequest(map[string]string{annTemplate: "template"})
	create := lifecycle.create
	lifecycle.create = func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		return nil, status.Error(codes.Unavailable, "interrupted create")
	}
	if _, err := e.RunPodSandbox(ctx, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("first RunPodSandbox = %v", err)
	}
	old, ok := e.getPod("cri-1")
	if !ok || old.State != criStateCreating {
		t.Fatalf("expected pending record, got %+v", old)
	}
	old.RuntimeNetwork = nil
	if err := e.putPod(old); err != nil {
		t.Fatal(err)
	}
	lifecycle.create = func(ctx context.Context, request *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		if request.GetOperationId() != old.CreateOperationID {
			t.Fatal("恢复待完成创建必须沿用原有 Operation ID")
		}
		response, err := create(ctx, request)
		response.Network = &runtimeapi.SandboxLiveNetwork{Mode: runtimeManagedNetworkMode, PodIp: "10.11.0.9", NetnsPath: path}
		return response, err
	}
	admin.getRuntime = func(context.Context, *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		t.Fatal("恢复创建应使用响应中的网络信息")
		return nil, nil
	}
	if _, err := e.RunPodSandbox(ctx, req); err != nil {
		t.Fatal(err)
	}
	record, _ := e.getPod("cri-1")
	if record.State != criStateReady || podIPFromRecord(record) != "10.11.0.9" {
		t.Fatalf("未补齐待完成记录的网络状态: %+v", record)
	}
}

func TestRuntimeManagedCreateQueriesOlderRuntimeBeforeReturning(t *testing.T) {
	for _, name := range []string{"direct", "kubelet"} {
		t.Run(name, func(t *testing.T) {
			e, _, admin, path := newRuntimeNetworkTestEngine(t)
			defer e.Close()
			req := criRunRequest(map[string]string{annTemplate: "template"})
			if name == "kubelet" {
				req.Config.LogDirectory = "/var/log/pods/default_pod-1_cri-1"
			}
			readNetwork := admin.getRuntime
			reads := 0
			admin.getRuntime = func(ctx context.Context, req *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
				reads++
				return readNetwork(ctx, req)
			}

			response, err := e.RunPodSandbox(context.Background(), req)
			if err != nil || reads != 1 {
				t.Fatalf("RunPodSandbox = %v, GetRuntime calls = %d", err, reads)
			}
			record, ok := e.getPod(response.GetPodSandboxId())
			if !ok || record.State != criStateReady ||
				podIPFromRecord(record) != "10.11.0.9" || record.RuntimeNetwork.NetNSPath != path {
				t.Fatalf("RunPodSandbox returned without persisting live network: %+v", record)
			}
		})
	}
}

func TestRuntimeManagedNetworkLifecycleAndOwnership(t *testing.T) {
	e, lifecycle, _, path := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	var order []string
	lifecycle.delete = func(_ context.Context, req *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
		order = append(order, "delete")
		return successfulDeleteOperation(req), nil
	}
	req := criRunRequest(map[string]string{annTemplate: "template"})
	if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("重复创建: %v", err)
	}
	rsp, err := e.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "cri-1"})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetStatus().GetNetwork().GetIp() != "10.11.0.9" || rsp.GetStatus().GetState() != runtime.PodSandboxState_SANDBOX_READY {
		t.Fatalf("Pod 状态: %+v", rsp)
	}
	restored := newWithClients(Config{}, e.store, lifecycle, e.admin)
	if err := restored.restorePods(); err != nil {
		t.Fatal(err)
	}
	rec, _ := restored.getPod("cri-1")
	if rec.RuntimeNetwork == nil || rec.CNIRecord != nil || podIPFromRecord(rec) != "10.11.0.9" {
		t.Fatalf("恢复后的网络所有权丢失: %+v", rec)
	}
	if _, err := e.PortForward(context.Background(), &runtime.PortForwardRequest{PodSandboxId: "cri-1", Port: []int32{8080}}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("原生网络 PortForward: %v", err)
	}
	order = nil
	if _, err := e.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, []string{"delete"}) {
		t.Fatalf("原生网络删除不应新增 HostPort 操作: %v", order)
	}
	rsp, err = e.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "cri-1"})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetStatus().GetNetwork().GetIp() != "" {
		t.Fatal("已释放的原生 IP 仍被回报")
	}
	if _, err := e.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("mux 删除了 Runtime 所有的 netns")
	}
}
func TestRuntimeManagedNetworkRejectsInvalidFacts(t *testing.T) {
	for _, ip := range []string{"", "169.254.0.21", "127.0.0.1", "0.0.0.0", "224.0.0.1", "::1", "bad"} {
		t.Run(ip, func(t *testing.T) {
			e, lifecycle, admin, _ := newRuntimeNetworkTestEngine(t)
			old := admin.getRuntime
			admin.getRuntime = func(ctx context.Context, r *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
				x, err := old(ctx, r)
				x.Network["pod_ip"] = ip
				return x, err
			}
			deletes := 0
			lifecycle.delete = func(_ context.Context, r *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
				deletes++
				return successfulDeleteOperation(r), nil
			}
			_, err := e.RunPodSandbox(context.Background(), criRunRequest(map[string]string{annTemplate: "template"}))
			if status.Code(err) != codes.FailedPrecondition || deletes != 1 || len(e.listPods()) != 0 {
				t.Fatalf("非法事实必须拒绝并只回收 VM: err=%v deletes=%d", err, deletes)
			}
		})
	}
}
func TestRuntimeManagedContainerPortDoesNotCreateHostPort(t *testing.T) {
	e, _, _, _ := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	err := validatePodPorts(&createPlan{podConfig: &runtime.PodSandboxConfig{
		PortMappings: []*runtime.PortMapping{{HostPort: 0, ContainerPort: 18080}},
	}})
	if err != nil {
		t.Fatalf("仅声明 containerPort 不应创建 HostPort 或 CNI 资源: err=%v", err)
	}
}

func TestRunPodSandboxResumesDirectSandboxWithNewNetwork(t *testing.T) {
	t.Run("success", func(t *testing.T) { testDirectSandboxResume(t, false) })
	t.Run("response-lost", func(t *testing.T) { testDirectSandboxResume(t, true) })
}

func testDirectSandboxResume(t *testing.T, loseResponse bool) {
	t.Helper()
	ctx := context.Background()
	e, lifecycle, admin, _ := newRuntimeNetworkTestEngine(t)
	req := criRunRequest(map[string]string{annTemplate: "template"})
	first, err := e.RunPodSandbox(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	id := first.GetPodSandboxId()
	record, _ := e.getPod(id)
	info := &runtimeapi.SandboxInfo{NativeSandboxId: record.NativeSandboxID, Phase: runtimeapi.SandboxPhase_RUNNING}
	lifecycle.get = func(context.Context, *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
		return info, nil
	}
	lifecycle.create = func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		t.Fatal("恢复不应再次创建实例")
		return nil, nil
	}
	admin.pause = func(_ context.Context, request *runtimeapi.SandboxPauseRequest) (*runtimeapi.SandboxPauseResponse, error) {
		info.Phase = runtimeapi.SandboxPhase_PAUSED
		return &runtimeapi.SandboxPauseResponse{Sandbox: info, Operation: &runtimeapi.OperationStatus{
			OperationId: request.GetOperationId(), Action: "pause-publish", State: "SUCCEEDED",
			Result: map[string]string{"snapshot_ref": "published-snapshot"},
		}}, nil
	}
	pause, err := e.AdminPauseSandbox(ctx, engine.SandboxRef{CRISandboxID: id}, engine.AdminOpOptions{OperationID: "pause"})
	if err != nil || !pause.SnapshotPersisted {
		t.Fatalf("pause = %+v, err = %v", pause, err)
	}
	resumes := 0
	admin.resume = func(_ context.Context, request *runtimeapi.SandboxResumeRequest) (*runtimeapi.SandboxResumeResponse, error) {
		resumes++
		if request.GetNativeSandboxId() != record.NativeSandboxID {
			t.Fatalf("resume targeted %q", request.GetNativeSandboxId())
		}
		info.Phase = runtimeapi.SandboxPhase_RUNNING
		if loseResponse {
			// Runtime 已恢复，但客户端未收到本次响应。
			return nil, status.Error(codes.DeadlineExceeded, "resume response timed out")
		}
		return &runtimeapi.SandboxResumeResponse{Sandbox: info}, nil
	}
	getRuntime := admin.getRuntime
	admin.getRuntime = func(ctx context.Context, request *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		facts, err := getRuntime(ctx, request)
		facts.Network["pod_ip"] = "10.11.0.17"
		return facts, err
	}
	if loseResponse {
		if _, err := e.RunPodSandbox(ctx, req); status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("resume error = %v", err)
		}
		e = newWithClients(Config{}, e.store, lifecycle, admin)
		if err := e.restorePods(); err != nil {
			t.Fatal(err)
		}
	}
	result, err := e.RunPodSandbox(ctx, req)
	if err != nil || result.GetPodSandboxId() != id || resumes != 1 {
		t.Fatalf("retry = %v, err = %v, resume calls = %d", result, err, resumes)
	}
	after, _ := e.getPod(id)
	if after.NativeSandboxID != record.NativeSandboxID || after.CreateOperationID != record.CreateOperationID ||
		after.State != criStateReady || after.RuntimeNetwork.PodIP != "10.11.0.17" {
		t.Fatalf("restored record = %+v", after)
	}
}

func TestRuntimeManagedRejectsHostPortBeforeCreatingVM(t *testing.T) {
	e, lifecycle, _, _ := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	lifecycle.create = func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		t.Fatal("拒绝HostPort后不应创建VM")
		return nil, nil
	}
	req := criRunRequest(map[string]string{annTemplate: "template"})
	req.Config.PortMappings = []*runtime.PortMapping{{HostPort: 30080, ContainerPort: 80}}
	if _, err := e.RunPodSandbox(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("必须明确拒绝HostPort: %v", err)
	}
	if len(e.listPods()) != 0 {
		t.Fatal("无效请求产生了资源")
	}
}
func TestRuntimeManagedNetworkIdentityWithoutHostNamespaceProbe(t *testing.T) {
	e, _, admin, path := newRuntimeNetworkTestEngine(t)
	if _, err := e.RunPodSandbox(context.Background(), criRunRequest(map[string]string{annTemplate: "template"})); err != nil {
		t.Fatal(err)
	}
	rec, _ := e.getPod("cri-1")
	old := admin.getRuntime
	admin.getRuntime = func(ctx context.Context, r *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		x, err := old(ctx, r)
		x.Network["pod_ip"] = "10.11.0.10"
		return x, err
	}
	if err := e.refreshRuntimeNetwork(context.Background(), &rec); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("不能接管不同地址: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ready, err := e.podNetworkReady(rec); err != nil || !ready {
		t.Fatalf("网络状态由 Runtime 提供，mux 不探测宿主 netns: %t %v", ready, err)
	}
}

func TestRuntimeManagedStatusAndPortForwardRejectReusedSlot(t *testing.T) {
	e, _, admin, _ := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	if _, err := e.RunPodSandbox(context.Background(), criRunRequest(map[string]string{annTemplate: "template"})); err != nil {
		t.Fatal(err)
	}
	old := admin.getRuntime
	admin.getRuntime = func(ctx context.Context, r *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		x, err := old(ctx, r)
		x.Network["pod_ip"] = "10.11.0.10"
		return x, err
	}
	rsp, err := e.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "cri-1"})
	if err != nil {
		t.Fatal(err)
	}
	if rsp.GetStatus().GetState() != runtime.PodSandboxState_SANDBOX_NOTREADY || rsp.GetStatus().GetNetwork().GetIp() != "" {
		t.Fatalf("不能报告复用后的旧IP: %+v", rsp)
	}
	if _, err = e.PortForward(context.Background(), &runtime.PortForwardRequest{PodSandboxId: "cri-1", Port: []int32{8080}}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("不能转发到复用IP: %v", err)
	}
}

func TestRuntimeManagedCreateKeepsVMOnTemporaryNetworkReadFailure(t *testing.T) {
	ctx := context.Background()
	e, lifecycle, admin, _ := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	create, getRuntime := lifecycle.create, admin.getRuntime
	creates := 0
	lifecycle.create = func(ctx context.Context, req *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		creates++
		return create(ctx, req)
	}
	lifecycle.delete = func(context.Context, *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
		t.Fatal("temporary network read failure deleted the VM")
		return nil, nil
	}
	admin.getRuntime = func(context.Context, *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		return nil, status.Error(codes.Unavailable, "temporary network read failure")
	}
	req := criRunRequest(map[string]string{annTemplate: "template"})
	if _, err := e.RunPodSandbox(ctx, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("first create: %v", err)
	}
	pending, ok := e.getPod("cri-1")
	if !ok || pending.State != criStateCreating || pending.NativeSandboxID == "" || pending.CreateOperationID == "" {
		t.Fatalf("pending record: %+v", pending)
	}
	admin.getRuntime = getRuntime
	restored := newWithClients(Config{}, e.store, lifecycle, admin)
	defer restored.Close()
	if err := restored.restorePods(); err != nil {
		t.Fatal(err)
	}
	resp, err := restored.RunPodSandbox(ctx, req)
	record, _ := restored.getPod("cri-1")
	if err != nil || resp.GetPodSandboxId() != "cri-1" || record.State != criStateReady ||
		record.NativeSandboxID != pending.NativeSandboxID || record.CreateOperationID != pending.CreateOperationID || creates != 1 {
		t.Fatalf("retry: response=%v error=%v record=%+v creates=%d", resp, err, record, creates)
	}
}

func TestRuntimeManagedStatusPersistsNetworkAfterResume(t *testing.T) {
	ctx := context.Background()
	e, lifecycle, admin, _ := newRuntimeNetworkTestEngine(t)
	defer e.Close()
	if _, err := e.RunPodSandbox(ctx, criRunRequest(map[string]string{annTemplate: "template"})); err != nil {
		t.Fatal(err)
	}
	// 模拟 Resume 清空旧地址后，Runtime 已恢复但 mux 尚未取回网络。
	record, _ := e.getPod("cri-1")
	record.State = criStateNotReady
	record.RuntimeNetwork = &runtimeNetworkRecord{Mode: runtimeManagedNetworkMode}
	if err := e.putPod(record); err != nil {
		t.Fatal(err)
	}
	getRuntime := admin.getRuntime
	admin.getRuntime = func(ctx context.Context, req *runtimeapi.SandboxGetRuntimeRequest) (*runtimeapi.SandboxRuntimeInfo, error) {
		info, err := getRuntime(ctx, req)
		info.Network["pod_ip"] = "10.11.0.10"
		return info, err
	}
	resp, err := e.PodSandboxStatus(ctx, &runtime.PodSandboxStatusRequest{PodSandboxId: "cri-1"})
	if err != nil || resp.GetStatus().GetState() != runtime.PodSandboxState_SANDBOX_READY ||
		resp.GetStatus().GetNetwork().GetIp() != "10.11.0.10" {
		t.Fatalf("status after resume: response=%v error=%v", resp, err)
	}
	restored := newWithClients(Config{}, e.store, lifecycle, admin)
	defer restored.Close()
	if err := restored.restorePods(); err != nil {
		t.Fatal(err)
	}
	saved, _ := restored.getPod("cri-1")
	if saved.State != criStateReady || podIPFromRecord(saved) != "10.11.0.10" {
		t.Fatalf("restored record: %+v", saved)
	}
}
