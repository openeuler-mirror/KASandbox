package engine

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Pod 状态的读写都经过 tracker 的同一把锁。写的一方是 StopPodSandbox、AdminPause，外加几个状态被
// 反复改写的 Pod；读的一方是 List、ListPodSandbox、State。用例在 -race 下跑，有一处绕开锁就会报
// 数据竞争。
func TestPodStateReadWriteGoThroughTrackerLock(t *testing.T) {
	client := &fakeSandboxServiceClient{}
	e := newTestGRPCE2BEngine(client)
	e.stateStore = newStateStoreTestStore(t)
	e.nodeName = "node-a"
	const n = 12
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("cri-%d", i)
		e.tracker.Add(ids[i], &podInfo{
			sandboxID: ids[i], e2bSandboxID: fmt.Sprintf("e2b-%d", i), state: stateRunning,
			createdAt: time.Now(), teamID: "team-a", nodeName: "node-a", templateID: "tmpl-a", buildID: "build-a",
		})
	}
	flipPods := make([]*podInfo, 4)
	for i := range flipPods {
		id := fmt.Sprintf("flip-%d", i)
		flipPods[i] = &podInfo{sandboxID: id, e2bSandboxID: "e2b-" + id, state: stateRunning, createdAt: time.Now()}
		e.tracker.Add(id, flipPods[i])
	}

	ctx := context.Background()
	stopReaders, stopFlips := make(chan struct{}), make(chan struct{})
	var readers, flips, writers sync.WaitGroup
	var reads atomic.Int64
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				for _, p := range e.tracker.List() {
					_ = e.tracker.State(p)
				}
				if _, err := e.ListPodSandbox(ctx, &runtime.ListPodSandboxRequest{}); err != nil {
					t.Errorf("ListPodSandbox: %v", err)
					return
				}
				reads.Add(1)
			}
		}()
	}
	for _, p := range flipPods {
		flips.Add(1)
		go func(p *podInfo) {
			defer flips.Done()
			for k := 0; ; k++ {
				select {
				case <-stopFlips:
					return
				default:
				}
				if k%2 == 0 {
					e.tracker.SetState(p, statePaused)
				} else {
					e.tracker.SetState(p, stateRunning)
				}
			}
		}(p)
	}
	for i, id := range ids {
		writers.Add(1)
		go func(i int, id string) {
			defer writers.Done()
			if i%2 == 0 {
				op := E2BOperation{
					OperationID: "op-" + id, CRISandboxID: id, E2BSandboxID: fmt.Sprintf("e2b-%d", i),
					TeamID: "team-a", TemplateID: "tmpl-snap", BuildID: "build-snap",
				}
				if _, _, err := e.AdminPause(ctx, op, 0); err != nil {
					t.Errorf("AdminPause %s: %v", id, err)
					return
				}
				if got := e.tracker.State(e.mustPod(t, id)); got != statePaused {
					t.Errorf("state of %s after AdminPause = %v, want paused", id, got)
				}
			}
			if _, err := e.StopPodSandbox(ctx, &runtime.StopPodSandboxRequest{PodSandboxId: id}); err != nil {
				t.Errorf("StopPodSandbox %s: %v", id, err)
			}
		}(i, id)
	}
	writers.Wait()
	// 读的一方至少再跑够一定次数，期间状态一直有人在改
	for deadline := time.Now().Add(5 * time.Second); reads.Load() < 200 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	close(stopFlips)
	flips.Wait()
	close(stopReaders)
	readers.Wait()

	if reads.Load() < 200 {
		t.Errorf("readers finished only %d rounds", reads.Load())
	}
	for _, id := range ids {
		if got := e.tracker.State(e.mustPod(t, id)); got != stateStopped {
			t.Errorf("state of %s = %v, want stopped", id, got)
		}
	}
}

func (e *grpcE2BEngine) mustPod(t *testing.T, id string) *podInfo {
	t.Helper()
	pod, ok := e.tracker.Get(id)
	if !ok {
		t.Errorf("pod %s not tracked", id)
	}
	return pod
}
