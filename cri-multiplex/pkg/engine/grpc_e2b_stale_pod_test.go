package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Pause 之后用同一个 e2b sandbox ID 建 Resume Pod，而源 Pod 的 Stop/Remove 晚到：
// 这里的用例都围绕“源 Pod 的清理不能删掉 Resume Pod 的沙箱”这一条。

func resumeRunReq(uid, e2bSandboxID string) *runtime.RunPodSandboxRequest {
	req := e2bRunReq(uid)
	req.Config.Annotations[annSandboxID] = e2bSandboxID
	return req
}

func stopAndRemovePod(t *testing.T, e *grpcE2BEngine, id string) {
	t.Helper()
	if _, err := e.StopPodSandbox(context.Background(), &runtime.StopPodSandboxRequest{PodSandboxId: id}); err != nil {
		t.Errorf("StopPodSandbox %s: %v", id, err)
	}
	if _, err := e.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: id}); err != nil {
		t.Errorf("RemovePodSandbox %s: %v", id, err)
	}
}

// 源 Pod 的 Stop/Remove 在 Resume Pod 建好之后到达。
func TestStalePodStopRemoveKeepsResumedSandbox(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("uid-old", &podInfo{
		sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused,
		createdAt: time.Now().Add(-time.Minute),
	})
	if _, err := e.RunPodSandbox(context.Background(), resumeRunReq("uid-new", "sbx-resume")); err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}

	stopAndRemovePod(t, e, "uid-old")
	if client.deleteCalls != 0 {
		t.Fatalf("orchestrator delete calls = %d (last %+v), want 0: the sandbox belongs to the resume pod", client.deleteCalls, client.lastDelete)
	}
	if _, ok := e.tracker.Get("uid-old"); ok {
		t.Fatal("source pod should be removed from tracker")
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

// 源 Pod 的 Stop/Remove 在 Resume Pod 创建途中到达：要等创建有了结果再判断归属，
// 创建成功就不删。
func TestStalePodStopWaitsForResumeCreation(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	entered, release := make(chan struct{}), make(chan struct{})
	client.createHook = func() { close(entered); <-release }
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("uid-old", &podInfo{sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused})

	created := make(chan error, 1)
	go func() {
		_, err := e.RunPodSandbox(context.Background(), resumeRunReq("uid-new", "sbx-resume"))
		created <- err
	}()
	<-entered
	cleaned := make(chan struct{})
	go func() {
		defer close(cleaned)
		stopAndRemovePod(t, e, "uid-old")
	}()
	select {
	case <-cleaned:
		t.Fatal("the source pod was cleaned up while the resume pod was still being created")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-created; err != nil {
		t.Fatalf("RunPodSandbox: %v", err)
	}
	<-cleaned

	if client.deleteCalls != 0 {
		t.Fatalf("orchestrator delete calls = %d, want 0", client.deleteCalls)
	}
	if !client.live["sbx-resume"] {
		t.Fatal("the resumed sandbox was deleted")
	}
	if got, ok := e.tracker.GetByE2B("sbx-resume"); !ok || got.sandboxID != "uid-new" {
		t.Fatalf("reverse index = (%+v, %v), want uid-new", got, ok)
	}
}

// 源 Pod 还在运行，Resume Pod 创建失败：源 Pod 仍是持有者，它的 Remove 必须把沙箱删掉，
// 不能因为有过一次创建就跳过删除而把 VM 留在 orchestrator 里。
func TestStalePodRemoveCleansSourceWhenResumeCreationFails(t *testing.T) {
	client := &fakeSandboxServiceClient{createErr: errors.New("create failed")}
	entered, release := make(chan struct{}), make(chan struct{})
	client.createHook = func() { close(entered); <-release }
	e := newTestGRPCE2BEngine(client)
	e.tracker.Add("uid-old", &podInfo{sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: stateRunning})

	created := make(chan error, 1)
	go func() {
		_, err := e.RunPodSandbox(context.Background(), resumeRunReq("uid-new", "sbx-resume"))
		created <- err
	}()
	<-entered
	removed := make(chan error, 1)
	go func() {
		_, err := e.RemovePodSandbox(context.Background(), &runtime.RemovePodSandboxRequest{PodSandboxId: "uid-old"})
		removed <- err
	}()
	select {
	case err := <-removed:
		t.Fatalf("the source pod was removed while the resume pod was still being created (err=%v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-created; err == nil {
		t.Fatal("RunPodSandbox should fail")
	}
	if err := <-removed; err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}

	if client.deleteCalls != 1 || client.lastDelete.SandboxId != "sbx-resume" {
		t.Fatalf("orchestrator delete: calls=%d req=%+v, want the source pod's sandbox deleted once", client.deleteCalls, client.lastDelete)
	}
	if _, ok := e.tracker.Get("uid-old"); ok {
		t.Fatal("source pod should be removed from tracker")
	}
	if _, ok := e.tracker.Get("uid-new"); ok {
		t.Fatal("the failed resume pod should not be tracked")
	}
}

// 源 Pod 只剩持久化记录（对账回收走这条路）时，同样不能删掉 Resume Pod 的沙箱。
func TestStalePodCleanupFromPersistedStateKeepsResumedSandbox(t *testing.T) {
	store := newCleanupTestStore(t)
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.stateStore = store
	old := &podInfo{sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: stateStopped, createdAt: time.Now().Add(-time.Minute)}
	if err := store.SaveE2BPod(old.toPersistedState()); err != nil {
		t.Fatal(err)
	}
	e.tracker.Add("uid-new", &podInfo{sandboxID: "uid-new", e2bSandboxID: "sbx-resume", state: stateRunning, createdAt: time.Now()})

	m := NewCleanupManager(store, e, nil, CleanupConfig{Enabled: true})
	if result := m.CleanupE2BSandbox(context.Background(), "uid-old", "non-active-state"); !result.Succeeded || result.Err != nil {
		t.Fatalf("cleanup result = %+v", result)
	}
	if client.deleteCalls != 0 {
		t.Fatalf("orchestrator delete calls = %d, want 0", client.deleteCalls)
	}
	if pods, _ := store.LoadE2BPods(); len(pods) != 0 {
		t.Fatalf("source pod state remains: %+v", pods)
	}
	if got, ok := e.tracker.GetByE2B("sbx-resume"); !ok || got.sandboxID != "uid-new" {
		t.Fatalf("reverse index = (%+v, %v), want uid-new", got, ok)
	}
}

// 重启恢复后，反查仍归后创建的 Resume Pod，与持久化记录的加载顺序无关。
func TestRestoreStateNewestPodOwnsSharedE2BSandboxID(t *testing.T) {
	base := time.Unix(1700000000, 0)
	pods := map[string]*podInfo{
		"uid-old": {sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused, createdAt: base},
		"uid-new": {sandboxID: "uid-new", e2bSandboxID: "sbx-resume", state: stateRunning, createdAt: base.Add(time.Minute)},
	}
	for _, order := range [][]string{{"uid-old", "uid-new"}, {"uid-new", "uid-old"}} {
		store := newCleanupTestStore(t)
		for _, id := range order {
			if err := store.SaveE2BPod(pods[id].toPersistedState()); err != nil {
				t.Fatal(err)
			}
		}
		e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
		e.stateStore = store
		if err := e.RestoreState(context.Background()); err != nil {
			t.Fatalf("RestoreState (saved %v): %v", order, err)
		}
		if owner, ok := e.tracker.E2BOwner("sbx-resume"); !ok || owner != "uid-new" {
			t.Fatalf("E2BOwner after restore (saved %v) = (%q, %v), want uid-new", order, owner, ok)
		}
	}
}

// Resume Pod 的创建与源 Pod 的 Stop/Remove 并发：不论谁先，创建成功后沙箱都必须还在，
// 反查都必须指向 Resume Pod。用 go test -race 运行。
func TestResumeRacesStalePodStopRemove(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	for i := 0; i < 200; i++ {
		old, fresh, sbx := fmt.Sprintf("uid-old-%d", i), fmt.Sprintf("uid-new-%d", i), fmt.Sprintf("sbx-%d", i)
		e.tracker.Add(old, &podInfo{sandboxID: old, e2bSandboxID: sbx, state: statePaused, createdAt: time.Now().Add(-time.Minute)})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := e.RunPodSandbox(context.Background(), resumeRunReq(fresh, sbx)); err != nil {
				t.Errorf("RunPodSandbox %s: %v", fresh, err)
			}
		}()
		go func() {
			defer wg.Done()
			stopAndRemovePod(t, e, old)
		}()
		wg.Wait()

		client.mu.Lock()
		alive := client.live[sbx]
		client.mu.Unlock()
		if !alive {
			t.Fatalf("iteration %d: the resumed sandbox %s was deleted by the source pod's cleanup", i, sbx)
		}
		if got, ok := e.tracker.GetByE2B(sbx); !ok || got.sandboxID != fresh {
			t.Fatalf("iteration %d: reverse index = (%+v, %v), want %s", i, got, ok, fresh)
		}
		stopAndRemovePod(t, e, fresh)
	}
}
