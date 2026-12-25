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
	// 源 Pod 的删除晚到，不能带走已经指向 Resume Pod 的反查
	tracker.Delete("pod-old")
	if got, ok := tracker.GetByE2B("sbx"); !ok || got.sandboxID != "pod-new" {
		t.Fatalf("GetByE2B after deleting the source pod = (%+v, %v), want pod-new", got, ok)
	}
	tracker.Delete("pod-new")
	if _, ok := tracker.E2BOwner("sbx"); ok {
		t.Fatal("e2b index should be gone once no pod carries the id")
	}
}

func TestPodTrackerDeleteHandsE2BIndexToNewestRemaining(t *testing.T) {
	tracker := newPodTracker()
	base := time.Unix(1700000000, 0)
	for i, id := range []string{"pod-1", "pod-2", "pod-3"} {
		tracker.Add(id, &podInfo{sandboxID: id, e2bSandboxID: "sbx", createdAt: base.Add(time.Duration(i) * time.Minute)})
	}
	for _, step := range []struct{ del, want string }{{"pod-3", "pod-2"}, {"pod-2", "pod-1"}} {
		tracker.Delete(step.del)
		if owner, ok := tracker.E2BOwner("sbx"); !ok || owner != step.want {
			t.Fatalf("E2BOwner after deleting %s = (%q, %v), want %s", step.del, owner, ok, step.want)
		}
	}
}
