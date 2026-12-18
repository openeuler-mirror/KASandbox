package agentenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	runtimeapi "github.com/cri-multiplex/pkg/agentenv/runtime/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type failingProjectionStore struct {
	*memoryStateStore
	fail bool
}

func (s *failingProjectionStore) SaveBackendState(path string, value any) error {
	if err := s.memoryStateStore.SaveBackendState(path, value); err != nil {
		return err
	}
	if s.fail {
		return errors.New("mock persistence failure")
	}
	return nil
}

func TestProjectionPersistenceRollback(t *testing.T) {
	e, base := newReadyContainerTestEngine(t)
	store := &failingProjectionStore{memoryStateStore: base}
	e.store = store
	request := criCreateContainerRequest("cri-1", "app", "agentenv.dev/app:v1", 0)
	// CRI 容器只投影状态，不执行 command/args。
	request.Config.Command = nil
	request.Config.Args = nil
	request.Config.LogPath = "app/0.log"
	created, err := e.CreateContainer(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetContainerId()
	wantLogPath := filepath.Join(e.containerLogDir, id+".log")
	info, err := e.ContainerStatus(context.Background(), &runtime.ContainerStatusRequest{ContainerId: id})
	if err != nil || info.GetStatus().GetLogPath() != wantLogPath {
		t.Fatalf("CRI 日志路径 = %q，期望 %q，错误: %v", info.GetStatus().GetLogPath(), wantLogPath, err)
	}
	store.fail = true
	if _, err := e.StartContainer(context.Background(), &runtime.StartContainerRequest{ContainerId: id}); err == nil {
		t.Fatal("未报告持久化失败")
	}
	record, _ := e.getContainer(id)
	if record.State != containerStateCreated {
		t.Fatal("失败写入污染状态")
	}
	var saved persistedAgentENVState
	if _, err := store.LoadBackendState(podStatePath, &saved); err != nil || len(saved.Containers) != 1 || saved.Containers[0].State != containerStateCreated {
		t.Fatal("失败写入污染共享 StateStore")
	}
	store.fail = false
	if _, err := e.StartContainer(context.Background(), &runtime.StartContainerRequest{ContainerId: id}); err != nil {
		t.Fatal(err)
	}
	// 无连接也能读取逻辑统计；不伪造 CPU、内存或磁盘指标。
	e.admin = nil
	stats, err := e.ContainerStats(context.Background(), &runtime.ContainerStatsRequest{ContainerId: id})
	if err != nil || stats.GetStats().GetAttributes().GetId() != id {
		t.Fatalf("统计身份: %v %v", stats, err)
	}
	if stats.Stats.Cpu != nil || stats.Stats.Memory != nil || stats.Stats.WritableLayer != nil {
		t.Fatal("逻辑投影不应返回 VM 指标")
	}
	list, err := e.ListContainerStats(context.Background(), &runtime.ListContainerStatsRequest{Filter: &runtime.ContainerStatsFilter{Id: "other"}})
	if err != nil || len(list.Stats) != 0 {
		t.Fatal("统计过滤失败")
	}
	if _, err := e.StopContainer(context.Background(), &runtime.StopContainerRequest{ContainerId: id}); err != nil {
		t.Fatal(err)
	}
	restored := newWithClients(Config{}, store, nil, nil)
	restored.containerLogDir = t.TempDir()
	if err := restored.restorePods(); err != nil {
		t.Fatal(err)
	}
	record, ok := restored.getContainer(id)
	if !ok || record.State != containerStateExited {
		t.Fatal("停止状态未持久化")
	}
	// 旧版持久化格式没有日志路径。恢复后应补齐实际可读的说明文件。
	wantLogPath = filepath.Join(restored.containerLogDir, id+".log")
	info, err = restored.ContainerStatus(context.Background(), &runtime.ContainerStatusRequest{ContainerId: id})
	if err != nil || info.GetStatus().GetLogPath() != wantLogPath {
		t.Fatalf("恢复后的 CRI 日志路径 = %q，期望 %q，错误: %v", info.GetStatus().GetLogPath(), wantLogPath, err)
	}
	log, err := os.ReadFile(wantLogPath)
	if err != nil {
		t.Fatal(err)
	}
	timestamp, line, _ := strings.Cut(string(log), " ")
	if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil || line != "stderr F "+containerLogNotice+"\n" {
		t.Fatalf("CRI 日志说明格式错误: %q, %v", log, err)
	}
}

func TestConcurrentProjectionWritesSurviveRestore(t *testing.T) {
	store := newMemoryStateStore()
	e := newWithClients(Config{}, store, nil, nil)
	var group sync.WaitGroup
	for i := 0; i < 20; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			if err := e.putPod(podRecord{CRISandboxID: fmt.Sprint(i), State: criStateCreating}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	group.Wait()
	restored := newWithClients(Config{}, store, nil, nil)
	if err := restored.restorePods(); err != nil {
		t.Fatal(err)
	}
	if len(restored.listPods()) != 20 {
		t.Fatal("并发写入丢失")
	}
}

func TestPodDeletionBatchRollback(t *testing.T) {
	e, base := newReadyContainerTestEngine(t)
	store := &failingProjectionStore{memoryStateStore: base, fail: true}
	e.store = store
	e.pods["cri-2"] = &podRecord{CRISandboxID: "cri-2"}
	batch := []podDeletion{
		{id: "cri-1", queuedAt: time.Now(), done: make(chan error, 1)},
		{id: "cri-2", queuedAt: time.Now(), done: make(chan error, 1)},
		{id: "missing", queuedAt: time.Now(), done: make(chan error, 1)},
	}
	e.persistPodDeletions(batch)
	for _, request := range batch[:2] {
		_, exists := e.getPod(request.id)
		if err := <-request.done; err == nil || !exists {
			t.Fatalf("删除失败后应保留 %s，存在=%t，错误=%v", request.id, exists, err)
		}
	}
	if err := <-batch[2].done; err != nil {
		t.Fatalf("删除不存在的 Sandbox 应保持幂等: %v", err)
	}
	store.fail = false
	e.persistPodDeletions(batch)
	for _, request := range batch {
		_, exists := e.getPod(request.id)
		if err := <-request.done; err != nil || exists {
			t.Fatalf("重试后应删除 %s，存在=%t，错误=%v", request.id, exists, err)
		}
	}
	var saved persistedAgentENVState
	if found, err := base.LoadBackendState(podStatePath, &saved); err != nil || !found || len(saved.Pods) != 0 {
		t.Fatalf("未持久化批量删除结果，找到=%t，剩余=%d，错误=%v", found, len(saved.Pods), err)
	}
}

func TestPodMutationBatchRollbackAndRetry(t *testing.T) {
	store := &failingProjectionStore{memoryStateStore: newMemoryStateStore(), fail: true}
	e := newWithClients(Config{}, store, nil, nil)
	makeMutation := func(id, state string) podMutation {
		return podMutation{done: make(chan error, 1), apply: func() (func(), bool) {
			previous, existed := e.pods[id]
			e.pods[id] = &podRecord{CRISandboxID: id, State: state, NativeSandboxID: "native-" + id}
			return func() {
				if existed {
					e.pods[id] = previous
				} else {
					delete(e.pods, id)
				}
			}, true
		}}
	}
	batch := []podMutation{makeMutation("a", criStateCreating), makeMutation("a", criStateReady), makeMutation("b", criStateCreating)}
	e.persistPodMutations(batch)
	for _, item := range batch {
		if err := <-item.done; err == nil {
			t.Fatal("批量持久化失败未返回错误")
		}
	}
	if len(e.listPods()) != 0 {
		t.Fatal("批量失败未按倒序回滚")
	}
	store.fail = false
	e.persistPodMutations(batch)
	for _, item := range batch {
		if err := <-item.done; err != nil {
			t.Fatal(err)
		}
	}
	restored := newWithClients(Config{}, store, nil, nil)
	if err := restored.restorePods(); err != nil {
		t.Fatal(err)
	}
	if a, ok := restored.getPod("a"); !ok || a.State != criStateReady {
		t.Fatalf("ready 恢复错误: %+v", a)
	}
	if b, ok := restored.getPod("b"); !ok || b.State != criStateCreating {
		t.Fatalf("creating 恢复错误: %+v", b)
	}
}

type blockedPendingStore struct {
	*memoryStateStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockedPendingStore) SaveBackendState(path string, value any) error {
	s.once.Do(func() { close(s.entered); <-s.release })
	return s.memoryStateStore.SaveBackendState(path, value)
}

func TestCreatingPersistsBeforeRuntimeCreate(t *testing.T) {
	store := &blockedPendingStore{memoryStateStore: newMemoryStateStore(), entered: make(chan struct{}), release: make(chan struct{})}
	called := make(chan error, 1)
	lifecycle := &fakeLifecycle{create: func(_ context.Context, _ *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		var saved persistedAgentENVState
		found, err := store.LoadBackendState(podStatePath, &saved)
		if err != nil || !found || len(saved.Pods) != 1 || saved.Pods[0].State != criStateCreating {
			called <- fmt.Errorf("调用 Runtime 前未持久化 creating: found=%t state=%+v error=%v", found, saved, err)
		} else {
			called <- nil
		}
		return nil, status.Error(codes.InvalidArgument, "模拟创建失败")
	}}
	e := newWithClients(Config{}, store, lifecycle, &fakeAdmin{})
	done := make(chan error, 1)
	go func() {
		_, err := e.RunPodSandbox(context.Background(), criRunRequest(map[string]string{annTemplate: "template"}))
		done <- err
	}()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("creating 未开始持久化")
	}
	select {
	case err := <-called:
		t.Fatalf("持久化完成前调用了 Runtime: %v", err)
	default:
	}
	close(store.release)
	select {
	case err := <-called:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("未调用 Runtime")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("创建请求未完成")
	}
}
