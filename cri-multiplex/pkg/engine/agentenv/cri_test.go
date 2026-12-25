package agentenv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	runtimeapi "github.com/cri-multiplex/pkg/agentenv/runtime/v1"
	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/server"
)

type memoryStateStore struct {
	mu              sync.Mutex
	routes          []engine.RouteRecord
	sections        map[string][]byte
	saveRouteCalls  int
	failSaveRouteAt int
}

func newMemoryStateStore() *memoryStateStore {
	return &memoryStateStore{sections: make(map[string][]byte)}
}

func (s *memoryStateStore) SaveRoute(record engine.RouteRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveRouteCalls++
	if s.failSaveRouteAt > 0 && s.saveRouteCalls == s.failSaveRouteAt {
		return errors.New("injected route save failure")
	}
	for i := range s.routes {
		if s.routes[i].Kind == record.Kind && s.routes[i].ID == record.ID {
			s.routes[i] = record
			return nil
		}
	}
	s.routes = append(s.routes, record)
	return nil
}

func (s *memoryStateStore) DeleteRoute(kind, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.routes[:0]
	for _, record := range s.routes {
		if record.Kind != kind || record.ID != id {
			out = append(out, record)
		}
	}
	s.routes = out
	return nil
}

func (s *memoryStateStore) LoadRoutes() ([]engine.RouteRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]engine.RouteRecord(nil), s.routes...), nil
}

func (s *memoryStateStore) SaveCleanupTask(engine.CleanupTask) error { return nil }
func (s *memoryStateStore) DeleteCleanupTask(string) error           { return nil }
func (s *memoryStateStore) LoadCleanupTasks() ([]engine.CleanupTask, error) {
	return nil, nil
}

func (s *memoryStateStore) SaveBackendState(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sections[path] = data
	return nil
}

func (s *memoryStateStore) LoadBackendState(path string, dst any) (bool, error) {
	s.mu.Lock()
	data, ok := s.sections[path]
	data = append([]byte(nil), data...)
	s.mu.Unlock()
	if !ok {
		return false, nil
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false, err
	}
	return true, nil
}

func (s *memoryStateStore) DeleteBackendState(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sections, path)
	return nil
}

func (s *memoryStateStore) UpdateBackendState(path string, _ reflect.Type, newValue func() any, mutate func(val any) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ptr := newValue()
	if data, ok := s.sections[path]; ok && len(data) > 0 {
		if err := json.Unmarshal(data, ptr); err != nil {
			return err
		}
	}
	changed, err := mutate(ptr)
	if err != nil || !changed {
		return err
	}
	data, err := json.Marshal(ptr)
	if err != nil {
		return err
	}
	s.sections[path] = data
	return nil
}

func newCRITestEngine(t *testing.T, lifecycle lifecycleAPI) (*Engine, *memoryStateStore) {
	t.Helper()
	store := newMemoryStateStore()
	instance := newWithClients(
		Config{RuntimeAddress: "passthrough:///agentenv-test", NodeName: "node-1", NodeIP: "10.0.0.1"},
		store,
		lifecycle,
		&fakeAdmin{},
	)
	return instance, store
}

func criRunRequest(annotations map[string]string) *runtime.RunPodSandboxRequest {
	return &runtime.RunPodSandboxRequest{
		RuntimeHandler: "agentenv",
		Config: &runtime.PodSandboxConfig{
			Metadata: &runtime.PodSandboxMetadata{
				Name:      "pod-1",
				Uid:       "cri-1",
				Namespace: "default",
			},
			Labels:      map[string]string{"app": "demo"},
			Annotations: annotations,
		},
	}
}

func TestDirectSandboxVisibility(t *testing.T) {
	const key = "flux-sandbox.io/direct"
	ctx := context.Background()
	instance, err := New(Config{RuntimeAddress: "passthrough:///agentenv-test", HideLabel: key + "=true"}, engine.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	instance.lifecycle = &fakeLifecycle{}
	instance.dialOnce.Do(func() {})
	for _, pod := range []podRecord{
		{CRISandboxID: "direct", NativeSandboxID: "native-direct", State: criStateNotReady, Labels: map[string]string{key: "true"}},
		{CRISandboxID: "regular", NativeSandboxID: "native-regular", State: criStateNotReady},
		{CRISandboxID: "managed", NativeSandboxID: "native-managed", State: criStateNotReady, PodUID: "uid", Namespace: "default", Name: "pod",
			LogDirectory: "/var/log/pods/default_pod_uid", Labels: map[string]string{key: "true"}},
	} {
		if err := instance.putPod(pod); err != nil {
			t.Fatal(err)
		}
		if err := instance.putContainer(containerRecord{CRISandboxID: pod.CRISandboxID,
			ContainerID: pod.CRISandboxID + "-app", State: containerStateCreated}); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name                        string
		selector                    map[string]string
		wantPods, wantContainerPods []string
	}{
		{name: "kubelet", wantPods: []string{"managed", "regular"}, wantContainerPods: []string{"managed", "regular"}},
		{name: "openfuyao", selector: map[string]string{key: "true"}, wantPods: []string{"direct", "managed"}, wantContainerPods: []string{"direct"}},
		{name: "wrong-value", selector: map[string]string{key: "false"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			pods, err := instance.ListPodSandbox(ctx, &runtime.ListPodSandboxRequest{
				Filter: &runtime.PodSandboxFilter{LabelSelector: test.selector},
			})
			if err != nil {
				t.Fatal(err)
			}
			containers, err := instance.ListContainers(ctx, &runtime.ListContainersRequest{
				Filter: &runtime.ContainerFilter{LabelSelector: test.selector},
			})
			if err != nil {
				t.Fatal(err)
			}
			var podIDs, containerPods []string
			for _, pod := range pods.GetItems() {
				podIDs = append(podIDs, pod.GetId())
			}
			for _, container := range containers.GetContainers() {
				containerPods = append(containerPods, container.GetPodSandboxId())
			}
			slices.Sort(podIDs)
			slices.Sort(containerPods)
			if !slices.Equal(podIDs, test.wantPods) || !slices.Equal(containerPods, test.wantContainerPods) {
				t.Fatalf("pods = %v, container pods = %v", podIDs, containerPods)
			}
		})
	}
}

func TestRunPodSandboxCreatesTemplateAndPersistsIDs(t *testing.T) {
	const nativeID = "019a0000-0000-7000-8000-000000000101"
	var captured *runtimeapi.SandboxCreateRequest
	lifecycle := &fakeLifecycle{create: func(_ context.Context, req *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		captured = req
		return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
			NativeSandboxId:  nativeID,
			ProductSandboxId: "cri-1",
			Phase:            runtimeapi.SandboxPhase_RUNNING,
		}}, nil
	}}
	instance, store := newCRITestEngine(t, lifecycle)

	resp, err := instance.RunPodSandbox(context.Background(), criRunRequest(map[string]string{
		annTemplate: "template-canonical",
	}))
	if err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}
	if resp.GetPodSandboxId() != "cri-1" {
		t.Fatalf("pod sandbox id = %q", resp.GetPodSandboxId())
	}
	if captured == nil || captured.GetSpec().GetSource().GetImage() != nil {
		t.Fatalf("create request did not use template source: %+v", captured)
	}
	spec := captured.GetSpec()
	if spec.GetProductSandboxId() != "cri-1" || spec.GetNativeSandboxId() != "" {
		t.Fatalf("ID contract mismatch: %+v", spec)
	}
	if spec.GetSource().GetTemplate().GetTemplateId() != "template-canonical" ||
		spec.GetSource().GetTemplate().GetBuildId() != "" {
		t.Fatalf("template source mismatch: %+v", spec.GetSource())
	}
	if spec.AutoPause == nil || spec.GetAutoPause() {
		t.Fatalf("auto_pause = %+v, want false", spec.AutoPause)
	}
	if captured.GetTimeoutSeconds() != defaultCRIOperationTimeoutSeconds {
		t.Fatalf("timeout = %d", captured.GetTimeoutSeconds())
	}
	if spec.GetMaxSandboxLengthHours() != defaultCRISandboxMaxLengthHours {
		t.Fatalf("max sandbox length = %d, want %d", spec.GetMaxSandboxLengthHours(), defaultCRISandboxMaxLengthHours)
	}
	record, ok := instance.getPod("cri-1")
	if !ok || record.NativeSandboxID != nativeID || record.TemplateID != "template-canonical" || record.State != criStateReady {
		t.Fatalf("pod state mismatch: %+v ok=%v", record, ok)
	}

	var persisted persistedAgentENVState
	found, err := store.LoadBackendState(podStatePath, &persisted)
	if err != nil || !found || len(persisted.Pods) != 1 {
		t.Fatalf("pod state not persisted: found=%v err=%v state=%+v", found, err, persisted)
	}
	if len(store.routes) != 0 {
		t.Fatal("AgentENV 私有映射不应扩展公共路由记录")
	}
}
func TestRunPodSandboxRequiresTemplateAndPodUID(t *testing.T) {
	instance, _ := newCRITestEngine(t, &fakeLifecycle{})

	if _, err := instance.RunPodSandbox(context.Background(), criRunRequest(nil)); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing template code = %v, want InvalidArgument", status.Code(err))
	}
	req := criRunRequest(map[string]string{annTemplate: "template-1"})
	req.Config.Metadata.Uid = ""
	if _, err := instance.RunPodSandbox(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing UID code = %v, want InvalidArgument", status.Code(err))
	}
}

func TestMuxCreateRestoresReadyPodAndRoute(t *testing.T) {
	for _, mode := range []string{"shared_store", "separate_stores"} {
		t.Run(mode, func(t *testing.T) {
			const criID = "cri-1"
			ctx := context.Background()
			projectionDir := t.TempDir()
			routeDir := projectionDir
			if mode == "separate_stores" {
				routeDir = t.TempDir()
			}
			info := &runtimeapi.SandboxInfo{
				NativeSandboxId:  "019a0000-0000-7000-8000-000000000101",
				ProductSandboxId: criID,
				Phase:            runtimeapi.SandboxPhase_RUNNING,
			}
			createCalls := 0
			lifecycle := &fakeLifecycle{
				create: func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
					createCalls++
					store, err := engine.NewJSONStateStore(projectionDir)
					if err != nil {
						return nil, err
					}
					var saved persistedAgentENVState
					if found, err := store.LoadBackendState(podStatePath, &saved); err != nil || !found ||
						len(saved.Pods) != 1 || saved.Pods[0].State != criStateCreating {
						t.Fatalf("Runtime Create 前缺少 creating 记录：%+v，错误=%v", saved, err)
					}
					return &runtimeapi.SandboxCreateResponse{Sandbox: info}, nil
				},
				get: func(context.Context, *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
					return info, nil
				},
			}
			openMux := func() *server.MuxServer {
				store, err := engine.NewJSONStateStore(projectionDir)
				if err != nil {
					t.Fatal(err)
				}
				routeStore := store
				if routeDir != projectionDir {
					routeStore, err = engine.NewJSONStateStore(routeDir)
					if err != nil {
						t.Fatal(err)
					}
				}
				reg := engine.NewRegistry("")
				instance := newWithClients(Config{}, store, lifecycle, &fakeAdmin{})
				if err := reg.Register(instance.Module()); err != nil {
					t.Fatal(err)
				}
				if err := reg.Freeze(); err != nil {
					t.Fatal(err)
				}
				return server.NewMuxServer(reg, routeStore, server.MuxOptions{})
			}
			req := criRunRequest(map[string]string{annTemplate: "template-1"})
			mux := openMux()
			if resp, err := mux.RunPodSandbox(ctx, req); err != nil || resp.GetPodSandboxId() != criID {
				t.Fatalf("创建结果：%v，错误=%v", resp, err)
			}
			if typ, ok := mux.Routes().PodBackend(criID); !ok || typ != engine.EngineTypeAgentENV {
				t.Fatalf("返回成功前未发布 AgentENV 路由：%s，存在=%t", typ, ok)
			}
			restarted := openMux()
			if err := restarted.RestoreState(ctx); err != nil {
				t.Fatal(err)
			}
			status, err := restarted.PodSandboxStatus(ctx, &runtime.PodSandboxStatusRequest{PodSandboxId: criID})
			if err != nil || status.GetStatus().GetState() != runtime.PodSandboxState_SANDBOX_READY ||
				status.GetStatus().GetNetwork().GetIp() != "10.244.0.5" {
				t.Fatalf("重启后未恢复 Pod 状态和路由：%v，错误=%v", status, err)
			}
			if resp, err := restarted.RunPodSandbox(ctx, req); err != nil || resp.GetPodSandboxId() != criID || createCalls != 1 {
				t.Fatalf("重放结果：%v，Runtime Create 次数=%d，错误=%v", resp, createCalls, err)
			}
		})
	}
}

func TestMuxCreateCleansUpWhenPodAndRouteWriteFails(t *testing.T) {
	const criID = "cri-1"
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	backup := filepath.Join(dir, "creating.json")
	store, err := engine.NewJSONStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	deleteCalls := 0
	lifecycle := &fakeLifecycle{
		create: func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			// 用同名目录阻断 ready 快照的原子替换，保留已落盘的 creating 快照。
			if err := os.Rename(statePath, backup); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(statePath, 0700); err != nil {
				t.Fatal(err)
			}
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
				NativeSandboxId:  "019a0000-0000-7000-8000-000000000101",
				ProductSandboxId: criID,
				Phase:            runtimeapi.SandboxPhase_RUNNING,
			}}, nil
		},
		delete: func(_ context.Context, req *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
			deleteCalls++
			if err := os.Remove(statePath); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(backup, statePath); err != nil {
				t.Fatal(err)
			}
			return successfulDeleteOperation(req), nil
		},
	}
	instance := newWithClients(Config{}, store, lifecycle, &fakeAdmin{})
	reg := engine.NewRegistry("")
	if err := reg.Register(instance.Module()); err != nil {
		t.Fatal(err)
	}
	if err := reg.Freeze(); err != nil {
		t.Fatal(err)
	}
	mux := server.NewMuxServer(reg, store, server.MuxOptions{})
	req := criRunRequest(map[string]string{annTemplate: "template-1"})
	if resp, err := mux.RunPodSandbox(context.Background(), req); resp != nil || status.Code(err) != codes.Internal {
		t.Fatalf("写盘失败后的 Create 结果：%v，错误=%v", resp, err)
	}
	if deleteCalls != 1 {
		t.Fatalf("回收 Runtime 实例的 Delete 次数 = %d，期望 1", deleteCalls)
	}
	if _, ok := mux.Routes().PodBackend(criID); ok {
		t.Fatal("失败的 Create 发布了内存路由")
	}
	reopened, err := engine.NewJSONStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := reopened.LoadRoutes()
	if err != nil || len(routes) != 0 {
		t.Fatalf("失败的 Create 留下了持久化路由：%+v，错误=%v", routes, err)
	}
	var saved persistedAgentENVState
	if found, err := reopened.LoadBackendState(podStatePath, &saved); err != nil || !found || len(saved.Pods) != 0 {
		t.Fatalf("失败的 Create 留下了 Pod 投影：%+v，存在=%t，错误=%v", saved, found, err)
	}
}

func TestKubeletSandboxUsesAdmittedTemplateAndNewCreateOperation(t *testing.T) {
	ctx := context.Background()
	const nativeID = "019a0000-0000-7000-8000-000000000101"
	var operations []string
	lifecycle := &fakeLifecycle{
		create: func(_ context.Context, req *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			operations = append(operations, req.GetOperationId())
			spec := req.GetSpec()
			if spec.GetMaxSandboxLengthHours() != 0 || spec.GetMetadata()[kubeletLifecycleKey] != kubeletLifecycleValue ||
				spec.GetSource().GetTemplate().GetTemplateId() != "resolved-template" {
				t.Fatalf("意外的 Kubernetes Sandbox 请求: %v", spec)
			}
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
				NativeSandboxId: nativeID, ProductSandboxId: spec.GetProductSandboxId(),
			}}, nil
		},
	}
	instance, _ := newCRITestEngine(t, lifecycle)
	req := criRunRequest(map[string]string{annTemplate: "alias", annAdmittedTemplate: "resolved-template"})
	req.Config.LogDirectory = "/custom/pod/logs/default_pod-1_cri-1"
	first, err := instance.RunPodSandbox(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	// kubelet 重建同一个 Pod，旧 Sandbox 的后续清理必须继续走旧 ID。
	req.Config.Metadata.Attempt = 1
	next, err := instance.RunPodSandbox(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.GetPodSandboxId() == next.GetPodSandboxId() || len(operations) != 2 || operations[0] == operations[1] {
		t.Fatalf("重建复用了旧 Sandbox 或 operation: %v %v %v", first, next, operations)
	}
	record, ok := instance.getPod(next.GetPodSandboxId())
	if !ok || podMetadata(record).GetAttempt() != 1 || record.PodUID != "cri-1" {
		t.Fatalf("重建未保留 Pod 归属和 attempt: %+v", record)
	}
}

func TestRunPodSandboxIsIdempotentForSamePodUID(t *testing.T) {
	const nativeID = "019a0000-0000-7000-8000-000000000102"
	createCalls := 0
	lifecycle := &fakeLifecycle{
		create: func(_ context.Context, _ *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			createCalls++
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
				NativeSandboxId:  nativeID,
				ProductSandboxId: "cri-1",
				Phase:            runtimeapi.SandboxPhase_RUNNING,
			}}, nil
		},
		get: func(_ context.Context, req *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
			if req.GetNativeSandboxId() != nativeID {
				return nil, status.Error(codes.NotFound, "not found")
			}
			return &runtimeapi.SandboxInfo{NativeSandboxId: nativeID, ProductSandboxId: "cri-1", Phase: runtimeapi.SandboxPhase_RUNNING}, nil
		},
	}
	instance, _ := newCRITestEngine(t, lifecycle)
	req := criRunRequest(map[string]string{annTemplate: "template-1"})
	if _, err := instance.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("first RunPodSandbox: %v", err)
	}
	if _, err := instance.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("second RunPodSandbox: %v", err)
	}
	if createCalls != 1 {
		t.Fatalf("create calls = %d, want 1", createCalls)
	}
}

func TestRunPodSandboxRollsBackReservationOnCreateFailure(t *testing.T) {
	lifecycle := &fakeLifecycle{create: func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		return nil, status.Error(codes.InvalidArgument, "runtime rejected the request")
	}}
	instance, _ := newCRITestEngine(t, lifecycle)
	_, err := instance.RunPodSandbox(context.Background(), criRunRequest(map[string]string{annTemplate: "template-1"}))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("create error code = %v", status.Code(err))
	}
	if _, ok := instance.getPod("cri-1"); ok {
		t.Fatal("reservation survived failed create")
	}
	if _, ok := instance.getPod("cri-1"); ok {
		t.Fatal("pod state survived failed create")
	}
}

func TestPodSandboxLifecycleProjection(t *testing.T) {
	const nativeID = "019a0000-0000-7000-8000-000000000103"
	deleted := false
	lifecycle := &fakeLifecycle{
		create: func(_ context.Context, _ *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
				NativeSandboxId:  nativeID,
				ProductSandboxId: "cri-1",
				Phase:            runtimeapi.SandboxPhase_RUNNING,
			}}, nil
		},
		get: func(_ context.Context, _ *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
			if deleted {
				return nil, status.Error(codes.NotFound, "deleted")
			}
			return &runtimeapi.SandboxInfo{NativeSandboxId: nativeID, ProductSandboxId: "cri-1", Phase: runtimeapi.SandboxPhase_RUNNING}, nil
		},
		list: func(context.Context, *runtimeapi.SandboxListRequest) (*runtimeapi.SandboxListResponse, error) {
			if deleted {
				return &runtimeapi.SandboxListResponse{}, nil
			}
			return &runtimeapi.SandboxListResponse{Sandboxes: []*runtimeapi.SandboxInfo{{
				NativeSandboxId: nativeID, ProductSandboxId: "cri-1", Phase: runtimeapi.SandboxPhase_RUNNING,
			}}}, nil
		},
		delete: func(_ context.Context, req *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
			if req.GetNativeSandboxId() != nativeID {
				t.Fatalf("delete native id = %q", req.GetNativeSandboxId())
			}
			deleted = true
			return successfulDeleteOperation(req), nil
		},
	}
	instance, _ := newCRITestEngine(t, lifecycle)
	req := criRunRequest(map[string]string{annTemplate: "template-1"})
	if _, err := instance.RunPodSandbox(context.Background(), req); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	statusResp, err := instance.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "cri-1"})
	if err != nil {
		t.Fatalf("PodSandboxStatus: %v", err)
	}
	if statusResp.GetStatus().GetState() != runtime.PodSandboxState_SANDBOX_READY || statusResp.GetStatus().GetCreatedAt() <= 0 {
		t.Fatalf("ready status mismatch: %+v", statusResp.GetStatus())
	}

	listResp, err := instance.ListPodSandbox(context.Background(), &runtime.ListPodSandboxRequest{Filter: &runtime.PodSandboxFilter{
		State:         &runtime.PodSandboxStateValue{State: runtime.PodSandboxState_SANDBOX_READY},
		LabelSelector: map[string]string{"app": "demo"},
	}})
	if err != nil {
		t.Fatalf("ListPodSandbox: %v", err)
	}
	if len(listResp.GetItems()) != 1 || listResp.GetItems()[0].GetId() != "cri-1" {
		t.Fatalf("list items = %+v", listResp.GetItems())
	}

	if _, err := instance.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
		t.Fatalf("StopPodSandbox: %v", err)
	}
	statusResp, err = instance.PodSandboxStatus(context.Background(), &runtime.PodSandboxStatusRequest{PodSandboxId: "cri-1"})
	if err != nil {
		t.Fatalf("PodSandboxStatus after stop: %v", err)
	}
	if statusResp.GetStatus().GetState() != runtime.PodSandboxState_SANDBOX_NOTREADY {
		t.Fatalf("stopped state = %v", statusResp.GetStatus().GetState())
	}

	if _, err := instance.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}
	if _, ok := instance.getPod("cri-1"); ok {
		t.Fatal("pod state survived remove")
	}
	if _, ok := instance.getPod("cri-1"); ok {
		t.Fatal("route survived remove")
	}
}

func TestRestoreStateRestoresRoutesAndCRIProjection(t *testing.T) {
	const nativeID = "019a0000-0000-7000-8000-000000000104"
	lifecycle := &fakeLifecycle{create: func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
			NativeSandboxId: nativeID, ProductSandboxId: "cri-1", Phase: runtimeapi.SandboxPhase_RUNNING,
		}}, nil
	}}
	instance, store := newCRITestEngine(t, lifecycle)
	if _, err := instance.RunPodSandbox(context.Background(), criRunRequest(map[string]string{
		annTemplate: "template-1",
	})); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	restored := newWithClients(
		Config{RuntimeAddress: "passthrough:///agentenv-test", NodeName: "node-1", NodeIP: "10.0.0.1"},
		store,
		lifecycle,
		&fakeAdmin{},
	)
	if err := restored.RestoreState(context.Background()); err != nil {
		t.Fatalf("RestoreState: %v", err)
	}
	route, ok := restored.getPod("cri-1")
	if !ok || route.CRISandboxID != "cri-1" {
		t.Fatalf("restored route mismatch: %+v ok=%v", route, ok)
	}
	record, ok := restored.getPod("cri-1")
	if !ok || record.NativeSandboxID != nativeID || record.TemplateID != "template-1" {
		t.Fatalf("restored pod mismatch: %+v ok=%v", record, ok)
	}
}

func TestStopThenRemoveDoesNotRepeatRuntimeDelete(t *testing.T) {
	const nativeID = "019a0000-0000-7000-8000-000000000720"
	deleteCalls := 0
	lifecycle := &fakeLifecycle{
		create: func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
				NativeSandboxId:  nativeID,
				ProductSandboxId: "cri-1",
				Phase:            runtimeapi.SandboxPhase_RUNNING,
			}}, nil
		},
		delete: func(_ context.Context, req *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
			deleteCalls++
			return successfulDeleteOperation(req), nil
		},
	}
	instance, _ := newCRITestEngine(t, lifecycle)
	if _, err := instance.RunPodSandbox(context.Background(), criRunRequest(map[string]string{
		annTemplate: "template-stop-remove",
	})); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	for i := 0; i < 2; i++ {
		if _, err := instance.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
			t.Fatalf("StopPodSandbox attempt %d: %v", i+1, err)
		}
	}
	if deleteCalls != 1 {
		t.Fatalf("runtime delete calls after repeated stop = %d, want 1", deleteCalls)
	}
	record, ok := instance.getPod("cri-1")
	if !ok || !record.RuntimeDeleted || record.State != criStateNotReady {
		t.Fatalf("stopped record = %+v ok=%v", record, ok)
	}

	if _, err := instance.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}
	if deleteCalls != 1 {
		t.Fatalf("runtime delete calls after remove = %d, want 1", deleteCalls)
	}
	if _, ok := instance.getPod("cri-1"); ok {
		t.Fatal("pod projection survived remove")
	}
	if _, ok := instance.getPod("cri-1"); ok {
		t.Fatal("pod route survived remove")
	}
}

func TestStopPodSandboxBindsDeleteOperationToNativeInstance(t *testing.T) {
	const (
		firstNativeID  = "019a0000-0000-7000-8000-000000000720"
		secondNativeID = "019a0000-0000-7000-8000-000000000721"
	)
	ctx := context.Background()
	criID := strings.Repeat("a", 100)
	operationTargets := map[string]string{"cri-stop:" + criID: firstNativeID}
	var operationIDs []string
	lifecycle := &fakeLifecycle{
		delete: func(_ context.Context, req *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
			operationID, nativeID := req.GetOperationId(), req.GetNativeSandboxId()
			if len(operationID) > 128 {
				t.Fatalf("operation ID length = %d, want at most 128 bytes", len(operationID))
			}
			operationIDs = append(operationIDs, operationID)
			if previous, ok := operationTargets[operationID]; ok && previous != nativeID {
				return nil, status.Error(codes.AlreadyExists, "delete operation targets a different native sandbox")
			}
			operationTargets[operationID] = nativeID
			if len(operationIDs) == 2 {
				return nil, status.Error(codes.DeadlineExceeded, "delete response timed out")
			}
			return successfulDeleteOperation(req), nil
		},
	}
	instance, _ := newCRITestEngine(t, lifecycle)
	stop := &runtime.StopPodSandboxRequest{PodSandboxId: criID}
	remove := &runtime.RemovePodSandboxRequest{PodSandboxId: criID}
	if err := instance.putPod(podRecord{CRISandboxID: criID, NativeSandboxID: firstNativeID, State: criStateReady}); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.StopPodSandbox(ctx, stop); err != nil {
		t.Fatalf("stop first sandbox: %v", err)
	}
	if _, err := instance.RemovePodSandbox(ctx, remove); err != nil {
		t.Fatalf("remove first sandbox: %v", err)
	}

	if err := instance.putPod(podRecord{CRISandboxID: criID, NativeSandboxID: secondNativeID, State: criStateReady}); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.StopPodSandbox(ctx, stop); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("stop second sandbox: got %v, want DeadlineExceeded", err)
	}
	if record, ok := instance.getPod(criID); !ok || record.RuntimeDeleted || record.NativeSandboxID != secondNativeID {
		t.Fatalf("sandbox record after timeout = %+v, found=%t", record, ok)
	}
	if _, err := instance.RemovePodSandbox(ctx, remove); err != nil {
		t.Fatalf("remove second sandbox after timeout: %v", err)
	}
	if len(operationIDs) != 3 || operationIDs[0] == operationIDs[1] || operationIDs[1] != operationIDs[2] {
		t.Fatalf("delete operation IDs = %q, want a new ID for the second sandbox and reuse on retry", operationIDs)
	}
	if _, ok := instance.getPod(criID); ok {
		t.Fatal("second sandbox record survived remove")
	}
}

func TestValidateDeleteOperationStatus(t *testing.T) {
	const expected = "cri-stop:cri-1"
	tests := []struct {
		name      string
		operation *runtimeapi.OperationStatus
		code      codes.Code
	}{
		{name: "succeeded", operation: &runtimeapi.OperationStatus{OperationId: expected, State: "SUCCEEDED"}, code: codes.OK},
		{name: "nil", operation: nil, code: codes.Internal},
		{name: "id mismatch", operation: &runtimeapi.OperationStatus{OperationId: "other", State: "SUCCEEDED"}, code: codes.Internal},
		{name: "unknown", operation: &runtimeapi.OperationStatus{OperationId: expected, State: "UNKNOWN", ErrorCode: "OUTCOME_UNKNOWN"}, code: codes.Unavailable},
		{name: "empty state", operation: &runtimeapi.OperationStatus{OperationId: expected}, code: codes.Unavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDeleteOperationStatus(expected, tt.operation)
			if got := status.Code(err); got != tt.code {
				t.Fatalf("code = %v, want %v; err=%v", got, tt.code, err)
			}
		})
	}
}

func TestStopPodSandboxRejectsUnknownDeleteOperation(t *testing.T) {
	const nativeID = "019a0000-0000-7000-8000-000000000719"
	lifecycle := &fakeLifecycle{
		create: func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
			return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{
				NativeSandboxId:  nativeID,
				ProductSandboxId: "cri-1",
				Phase:            runtimeapi.SandboxPhase_RUNNING,
			}}, nil
		},
		delete: func(_ context.Context, req *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
			return &runtimeapi.OperationStatus{
				OperationId:  req.GetOperationId(),
				Action:       "delete",
				State:        "UNKNOWN",
				ErrorCode:    "OUTCOME_UNKNOWN",
				ErrorMessage: "Runtime restarted before delete reached a terminal state",
			}, nil
		},
	}
	instance, _ := newCRITestEngine(t, lifecycle)
	request := criRunRequest(map[string]string{
		annTemplate: "template-unknown-delete",
	})
	if _, err := instance.RunPodSandbox(context.Background(), request); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	if _, err := instance.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: "cri-1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("StopPodSandbox code = %v, want Unavailable; err=%v", status.Code(err), err)
	}
	record, ok := instance.getPod("cri-1")
	if !ok || record.State != criStateReady {
		t.Fatalf("pod record after failed stop = %+v, ok=%v; want READY projection retained", record, ok)
	}
	if _, ok := instance.getPod("cri-1"); !ok {
		t.Fatal("route was removed after UNKNOWN delete operation")
	}

	if _, err := instance.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "cri-1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("RemovePodSandbox code = %v, want Unavailable; err=%v", status.Code(err), err)
	}
	if _, ok := instance.getPod("cri-1"); !ok {
		t.Fatal("pod record was removed after UNKNOWN delete operation")
	}
	if _, ok := instance.getPod("cri-1"); !ok {
		t.Fatal("route was removed after UNKNOWN delete operation")
	}
}

// CRI、Runtime 和 Admin 对同一 Pod 使用相同的逻辑 ID。
func TestUnifiedSandboxIdentity(t *testing.T) {
	lifecycle := &fakeLifecycle{create: func(_ context.Context, req *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		return &runtimeapi.SandboxCreateResponse{Sandbox: &runtimeapi.SandboxInfo{NativeSandboxId: "native-unified", ProductSandboxId: req.GetSpec().GetProductSandboxId()}}, nil
	}}
	instance, store := newCRITestEngine(t, lifecycle)
	request := criRunRequest(map[string]string{annTemplate: "template-1"})
	response, err := instance.RunPodSandbox(context.Background(), request)
	if err != nil || response.GetPodSandboxId() != "cri-1" {
		t.Fatalf("create: %v %v", response, err)
	}
	record, ok := instance.getPod("cri-1")
	if !ok || podMetadata(record).GetUid() != "cri-1" {
		t.Fatalf("metadata lost: %+v", record)
	}
	if _, ok := store.sections["agentenv.id_map"]; ok {
		t.Fatal("duplicate ID mapping persisted")
	}
	for _, ref := range []engine.SandboxRef{{CRISandboxID: "cri-1"}, {SandboxID: "cri-1"}} {
		mapping, err := instance.resolveMapping(ref)
		if err != nil || mapping.NativeSandboxID != "native-unified" {
			t.Fatalf("Admin mapping: %+v %v", mapping, err)
		}
	}
	if _, err := instance.resolveMapping(engine.SandboxRef{CRISandboxID: "cri-1", SandboxID: "another"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("mismatch: %v", err)
	}
}

func TestRestoreRejectsOldLogicalIDMapping(t *testing.T) {
	instance, store := newCRITestEngine(t, &fakeLifecycle{})
	store.sections[podStatePath] = []byte(`{"pods":[{"cri_sandbox_id":"old-cri","native_sandbox_id":"native","annotations":{"sandbox.cri/sandbox-id":"old-product"},"state":"ready"}]}`)
	if err := instance.RestoreState(context.Background()); err == nil {
		t.Fatal("silently accepted incompatible old ID mapping")
	}
}

func TestRestoreKeepsPodUIDWithObsoleteSandboxIDAnnotation(t *testing.T) {
	instance, store := newCRITestEngine(t, &fakeLifecycle{})
	store.sections[podStatePath] = []byte(`{"pods":[{"cri_sandbox_id":"pod-uid","pod_uid":"pod-uid","native_sandbox_id":"native","annotations":{"sandbox.cri/sandbox-id":"ignored"},"state":"ready"}]}`)
	if err := instance.RestoreState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := instance.getPod("pod-uid"); !ok {
		t.Fatal("未按 Pod UID 恢复 Sandbox")
	}
}
