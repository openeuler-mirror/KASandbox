package engine

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestPodTrackerAddGetDelete(t *testing.T) {
	tracker := newPodTracker()
	info := &podInfo{sandboxID: "pod-a", state: stateRunning}

	tracker.Add("pod-a", info)
	got, ok := tracker.Get("pod-a")
	if !ok || got != info {
		t.Fatalf("Get returned (%v, %v), want original info", got, ok)
	}

	tracker.Delete("pod-a")
	if _, ok := tracker.Get("pod-a"); ok {
		t.Fatal("pod should be deleted")
	}
}

func TestPodTrackerListSkipsRemoved(t *testing.T) {
	tracker := newPodTracker()
	tracker.Add("running", &podInfo{sandboxID: "running", state: stateRunning})
	tracker.Add("stopped", &podInfo{sandboxID: "stopped", state: stateStopped})
	tracker.Add("removed", &podInfo{sandboxID: "removed", state: stateRemoved})

	items := tracker.List()
	if len(items) != 2 {
		t.Fatalf("List returned %d items, want 2", len(items))
	}
	for _, item := range items {
		if item.sandboxID == "removed" {
			t.Fatal("List should not return removed pod")
		}
	}
}

func TestPodTrackerBidirectionalIndex(t *testing.T) {
	tracker := newPodTracker()
	tracker.Add("pod-a", &podInfo{sandboxID: "pod-a", e2bSandboxID: "e2b-a", state: stateRunning})
	tracker.Add("pod-b", &podInfo{sandboxID: "pod-b", state: stateRunning}) // 无 e2b ID，不索引

	got, ok := tracker.GetByE2B("e2b-a")
	if !ok || got.sandboxID != "pod-a" {
		t.Fatalf("GetByE2B returned (%+v, %v), want pod-a", got, ok)
	}
	if _, ok := tracker.GetByE2B("pod-b"); ok {
		t.Fatal("pod without e2bSandboxID should not be indexed")
	}

	// 覆盖 Add 时旧反查被清掉
	tracker.Add("pod-a", &podInfo{sandboxID: "pod-a", e2bSandboxID: "e2b-a2", state: stateRunning})
	if _, ok := tracker.GetByE2B("e2b-a"); ok {
		t.Fatal("stale e2b index should be removed on re-add")
	}
	got, ok = tracker.GetByE2B("e2b-a2")
	if !ok || got.sandboxID != "pod-a" {
		t.Fatalf("GetByE2B after re-add returned (%+v, %v), want pod-a", got, ok)
	}

	tracker.Delete("pod-a")
	if _, ok := tracker.GetByE2B("e2b-a2"); ok {
		t.Fatal("e2b index should be removed on delete")
	}
}

func TestPodTrackerConcurrentAccess(t *testing.T) {
	tracker := newPodTracker()
	var wg sync.WaitGroup

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("pod-%d", i)
			tracker.Add(id, &podInfo{sandboxID: id, state: stateRunning})
			_, _ = tracker.Get(id)
			_ = tracker.List()
			if i%2 == 0 {
				tracker.Delete(id)
			}
		}(i)
	}
	wg.Wait()
}

func TestPodTrackerResumePodTakesOverE2BIndex(t *testing.T) {
	tracker := newPodTracker()
	base := time.Unix(1700000000, 0)
	tracker.Add("pod-old", &podInfo{sandboxID: "pod-old", e2bSandboxID: "sbx", state: statePaused, createdAt: base})
	tracker.Add("pod-new", &podInfo{sandboxID: "pod-new", e2bSandboxID: "sbx", state: stateRunning, createdAt: base.Add(time.Minute)})

	if owner, ok := tracker.E2BOwner("sbx"); !ok || owner != "pod-new" {
		t.Fatalf("E2BOwner = (%q, %v), want pod-new", owner, ok)
	}
	// 旧 Pod 的删除晚到，不能带走已经指向 Resume Pod 的反查
	tracker.Delete("pod-old")
	if got, ok := tracker.GetByE2B("sbx"); !ok || got.sandboxID != "pod-new" {
		t.Fatalf("GetByE2B after deleting the old pod = (%+v, %v), want pod-new", got, ok)
	}
	tracker.Delete("pod-new")
	if _, ok := tracker.E2BOwner("sbx"); ok {
		t.Fatal("e2b index should be gone once no pod carries the id")
	}
}

func TestPodTrackerE2BIndexIgnoresRestoreOrder(t *testing.T) {
	base := time.Unix(1700000000, 0)
	old := &podInfo{sandboxID: "pod-old", e2bSandboxID: "sbx", state: statePaused, createdAt: base}
	resumed := &podInfo{sandboxID: "pod-new", e2bSandboxID: "sbx", state: stateRunning, createdAt: base.Add(time.Minute)}

	// 重启后从持久化状态恢复，加载顺序不定：先加载到 Resume Pod 时，旧 Pod 不能抢回反查
	tracker := newPodTracker()
	tracker.Add(resumed.sandboxID, resumed)
	tracker.Add(old.sandboxID, old)
	if owner, _ := tracker.E2BOwner("sbx"); owner != "pod-new" {
		t.Fatalf("E2BOwner = %q, want pod-new", owner)
	}

	// 持有者先被删时，反查交还给还在的同 ID 记录
	tracker.Delete("pod-new")
	if owner, ok := tracker.E2BOwner("sbx"); !ok || owner != "pod-old" {
		t.Fatalf("E2BOwner after deleting the owner = (%q, %v), want pod-old", owner, ok)
	}
}

func TestPodTrackerReserveE2BCoversCreation(t *testing.T) {
	tracker := newPodTracker()
	tracker.Add("pod-old", &podInfo{sandboxID: "pod-old", e2bSandboxID: "sbx", state: statePaused})

	release := tracker.ReserveE2B("sbx", "pod-new")
	if owner, ok := tracker.E2BOwner("sbx"); !ok || owner != "pod-new" {
		t.Fatalf("E2BOwner during creation = (%q, %v), want pod-new", owner, ok)
	}
	// 管理面按 e2b ID 的反查在新 Pod 记录加入之前仍指向旧 Pod
	if got, ok := tracker.GetByE2B("sbx"); !ok || got.sandboxID != "pod-old" {
		t.Fatalf("GetByE2B during creation = (%+v, %v), want pod-old", got, ok)
	}
	release()
	// 创建失败、没有加入记录时，持有者回到旧 Pod
	if owner, _ := tracker.E2BOwner("sbx"); owner != "pod-old" {
		t.Fatalf("E2BOwner after a failed creation = %q, want pod-old", owner)
	}
	tracker.ReserveE2B("", "pod-x")()
}
