package e2b

import (
	"context"
	"testing"
	"time"

	"github.com/cri-multiplex/pkg/orchestrator"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// AdminCreate 的调用方可以指定 StartTime，Resume Pod 的 createdAt 可能比源 Pod 还早。重启后的归属
// 要按实际加入的先后还原，源 Pod 的清理不能删掉恢复出来的沙箱。
func TestRestoreStateOwnerFollowsJoinOrderNotStartTime(t *testing.T) {
	store := newCleanupTestStore(t)
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.stateStore = store
	now := time.Now()
	old := &podInfo{sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused, createdAt: now}
	e.tracker.Add("uid-old", old)
	e.persistPodState(old)
	req := adminCreateReq("sbx-resume")
	req.StartTime = timestamppb.New(now.Add(-time.Hour))
	if _, err := e.AdminCreate(context.Background(), req); err != nil {
		t.Fatalf("AdminCreate: %v", err)
	}
	resumed, ok := e.tracker.Get("sbx-resume")
	if !ok || !resumed.createdAt.Before(old.createdAt) || resumed.joinSeq <= old.joinSeq {
		t.Fatalf("resume pod = %+v, want an earlier createdAt and a later join sequence than the source pod", resumed)
	}

	client := &fakeSandboxServiceClient{}
	restarted := newTestGRPCE2BEngine(client)
	restarted.stateStore = store
	if err := restarted.RestoreState(context.Background()); err != nil {
		t.Fatalf("RestoreState: %v", err)
	}
	if owner, ok := restarted.tracker.E2BOwner("sbx-resume"); !ok || owner != "sbx-resume" {
		t.Fatalf("E2BOwner after restart = (%q, %v), want the resume pod sbx-resume", owner, ok)
	}
	stopAndRemovePod(t, restarted, "uid-old")
	if client.deleteCalls != 0 {
		t.Fatalf("orchestrator delete calls while cleaning the source pod = %d (last %+v), want 0", client.deleteCalls, client.lastDelete)
	}

	// 重启后新加入的记录，序号排在放回的记录之后
	back, _ := restarted.tracker.Get("sbx-resume")
	fresh := &podInfo{sandboxID: "uid-fresh", e2bSandboxID: "sbx-other", state: stateRunning}
	restarted.tracker.Add("uid-fresh", fresh)
	if fresh.joinSeq <= back.joinSeq {
		t.Fatalf("join sequence of a pod added after restart = %d, want it after the restored %d", fresh.joinSeq, back.joinSeq)
	}
}

// 旧版本留下的记录没有加入序号：运行中的算后加入，都不在运行中时再看 createdAt。结果与落盘顺序无关。
func TestRestoreStateLegacyRecordsWithoutJoinSeq(t *testing.T) {
	base := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name               string
		oldState, newState e2bState
		oldAt, newAt       time.Time
		want               string
	}{
		{"running resume pod with an earlier start time", statePaused, stateRunning, base, base.Add(-time.Hour), "uid-new"},
		{"stopped source pod with a later start time", stateStopped, stateRunning, base.Add(time.Hour), base, "uid-new"},
		{"both paused, the later start time owns", statePaused, statePaused, base, base.Add(time.Minute), "uid-new"},
	} {
		pods := map[string]*podInfo{
			"uid-old": {sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: tc.oldState, createdAt: tc.oldAt},
			"uid-new": {sandboxID: "uid-new", e2bSandboxID: "sbx-resume", state: tc.newState, createdAt: tc.newAt},
		}
		for _, order := range [][]string{{"uid-old", "uid-new"}, {"uid-new", "uid-old"}} {
			store := newCleanupTestStore(t)
			for _, id := range order {
				if err := saveE2BPodTo(store, pods[id].toPersistedState()); err != nil {
					t.Fatal(err)
				}
			}
			e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
			e.stateStore = store
			if err := e.RestoreState(context.Background()); err != nil {
				t.Fatalf("%s: RestoreState (saved %v): %v", tc.name, order, err)
			}
			if owner, ok := e.tracker.E2BOwner("sbx-resume"); !ok || owner != tc.want {
				t.Fatalf("%s: E2BOwner after restore (saved %v) = (%q, %v), want %s", tc.name, order, owner, ok, tc.want)
			}
		}
	}
}

// 对账时用 orchestrator 里活着的实例核对归属：恰好只有一条记录的 execution ID 对得上时归它。
func TestRestoreStateOwnerCorrectedByLiveExecution(t *testing.T) {
	base := time.Unix(1700000000, 0)
	live := func(execID string) *orchestrator.SandboxListResponse {
		return &orchestrator.SandboxListResponse{Sandboxes: []*orchestrator.RunningSandbox{
			{Config: &orchestrator.SandboxConfig{SandboxId: "sbx-resume", ExecutionId: execID}},
		}}
	}
	for _, tc := range []struct {
		name             string
		oldExec, newExec string
		list             *orchestrator.SandboxListResponse
		want             string
	}{
		{"the live execution belongs to the resume pod", "exec-old", "exec-new", live("exec-new"), "uid-new"},
		{"the live execution belongs to the source pod", "exec-old", "exec-new", live("exec-old"), "uid-old"},
		{"both records carry the live execution", "exec-same", "exec-same", live("exec-same"), "uid-old"},
		{"no record carries the live execution", "exec-old", "exec-new", live("exec-other"), "uid-old"},
		{"the sandbox is not running", "exec-old", "exec-new", &orchestrator.SandboxListResponse{}, "uid-old"},
	} {
		// 两条都是没有序号的旧记录，都已暂停，源 Pod 的 createdAt 更晚：只看记录的话归源 Pod
		store := newCleanupTestStore(t)
		for _, p := range []*podInfo{
			{sandboxID: "uid-old", e2bSandboxID: "sbx-resume", state: statePaused, createdAt: base.Add(time.Minute), executionID: tc.oldExec},
			{sandboxID: "uid-new", e2bSandboxID: "sbx-resume", state: statePaused, createdAt: base, executionID: tc.newExec},
		} {
			if err := saveE2BPodTo(store, p.toPersistedState()); err != nil {
				t.Fatal(err)
			}
		}
		e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{listResp: tc.list})
		e.stateStore = store
		if err := e.RestoreState(context.Background()); err != nil {
			t.Fatalf("%s: RestoreState: %v", tc.name, err)
		}
		if owner, ok := e.tracker.E2BOwner("sbx-resume"); !ok || owner != tc.want {
			t.Fatalf("%s: E2BOwner = (%q, %v), want %s", tc.name, owner, ok, tc.want)
		}
	}
}

// 加入序号由 tracker 按 Add 的先后发放，继承者按它选，与 createdAt 无关；Restore 保留原序号。
func TestPodTrackerJoinSeq(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tracker := newPodTracker()
	for i, id := range []string{"pod-1", "pod-2", "pod-3"} {
		// createdAt 故意与加入顺序相反
		tracker.Add(id, &podInfo{sandboxID: id, e2bSandboxID: "sbx", createdAt: base.Add(-time.Duration(i) * time.Hour)})
	}
	for _, step := range []struct{ del, want string }{{"pod-3", "pod-2"}, {"pod-2", "pod-1"}} {
		tracker.Delete(step.del)
		if owner, ok := tracker.E2BOwner("sbx"); !ok || owner != step.want {
			t.Fatalf("E2BOwner after deleting %s = (%q, %v), want %s", step.del, owner, ok, step.want)
		}
	}

	restored := podInfoFromPersistedState((&podInfo{sandboxID: "pod-r", e2bSandboxID: "sbx-r", joinSeq: 7}).toPersistedState())
	if restored.joinSeq != 7 {
		t.Fatalf("join sequence after a persist round trip = %d, want 7", restored.joinSeq)
	}
	other := newPodTracker()
	other.Restore("pod-r", restored)
	added := &podInfo{sandboxID: "pod-n", e2bSandboxID: "sbx-r"}
	other.Add("pod-n", added)
	if restored.joinSeq != 7 || added.joinSeq != 8 {
		t.Fatalf("join sequences = restored %d, added %d, want 7 and 8", restored.joinSeq, added.joinSeq)
	}
	if !other.SetE2BOwner("sbx-r", "pod-r") || other.SetE2BOwner("sbx-r", "pod-missing") || other.SetE2BOwner("sbx-x", "pod-r") {
		t.Fatal("SetE2BOwner should accept only a tracked pod that carries the e2b sandbox id")
	}
	if owner, _ := other.E2BOwner("sbx-r"); owner != "pod-r" {
		t.Fatalf("E2BOwner after SetE2BOwner = %q, want pod-r", owner)
	}
}
