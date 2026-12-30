package e2b

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/engine/util"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// A sandbox that took its network from the pool keeps the pool netns name; restarting cri-multiplex must not tear
// that network down, only the entries nobody uses.
func TestCleanupStaleCNIPoolKeepsNetworksInUse(t *testing.T) {
	netnsDir := t.TempDir()
	for _, name := range []string{"e2b-pool0000000a", "e2b-pool0000000b"} {
		if err := os.WriteFile(filepath.Join(netnsDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := engine.NewJSONStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveE2BPodTo(store, E2BPodState{
		SandboxID: "running-sandbox",
		CNIRecord: &util.CNIRecord{
			SandboxID: "pool0000000a",
			NetNSName: "e2b-pool0000000a",
			NetNSPath: filepath.Join(netnsDir, "e2b-pool0000000a"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeCNIManager{}
	e := &Engine{
		cniConfig:  util.CNIConfig{NetNSDir: netnsDir, NetNSPrefix: "e2b-"},
		cniManager: fake,
		stateStore: store,
	}

	e.cleanupStaleCNIPool()

	if len(fake.delIDs) != 1 || fake.delIDs[0] != "pool0000000b" {
		t.Fatalf("CNI DEL called for %v, want only the unused entry pool0000000b", fake.delIDs)
	}
}

// Every DEL that no request bounds has a deadline of its own: a hung plugin must not hold the lock of a sandbox, or
// the start of the process, forever.
func TestCNIDelIsBounded(t *testing.T) {
	for name, run := range map[string]func(*Engine, *fakeSandboxServiceClient){
		"create fails": func(e *Engine, client *fakeSandboxServiceClient) {
			client.createErr = errors.New("create failed")
			_, _ = e.RunPodSandbox(context.Background(), e2bRunReq("uid-a"))
		},
		"stale record": func(e *Engine, _ *fakeSandboxServiceClient) {
			e.cleanupStalePodResources(&podInfo{sandboxID: "uid-a", cniRecord: &util.CNIRecord{SandboxID: "uid-a"}})
		},
		"pool drain": func(e *Engine, _ *fakeSandboxServiceClient) {
			e.cniPoolCtx, e.cniPoolCancel = context.WithCancel(context.Background())
			e.cniPoolReady = make(chan *util.CNIRecord, 1)
			e.cniPoolReady <- &util.CNIRecord{SandboxID: "pool0000000a"}
			e.stopCNIPool()
		},
	} {
		t.Run(name, func(t *testing.T) {
			client, cni := &fakeSandboxServiceClient{}, &fakeCNIManager{}
			e := newTestGRPCE2BEngine(client)
			e.cniConfig.Enabled, e.cniManager = true, cni
			run(e, client)
			if cni.delCalls != 1 || cni.unbounded != 0 {
				t.Errorf("DEL calls = %d, without a deadline = %d; want 1, 0", cni.delCalls, cni.unbounded)
			}
		})
	}
}

// With a hung plugin the startup cleanup gives up after one timeout and leaves the rest to the reconcile.
func TestCleanupStaleCNIPoolStopsAtHungPlugin(t *testing.T) {
	netnsDir := t.TempDir()
	for _, name := range []string{"e2b-pool0000000a", "e2b-pool0000000b"} {
		if err := os.WriteFile(filepath.Join(netnsDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cni := &fakeCNIManager{delErr: context.DeadlineExceeded}
	e := &Engine{cniConfig: util.CNIConfig{NetNSDir: netnsDir}, cniManager: cni}

	e.cleanupStaleCNIPool()

	if cni.delCalls != 1 || cni.unbounded != 0 {
		t.Errorf("DEL calls = %d, without a deadline = %d; want 1, 0", cni.delCalls, cni.unbounded)
	}
}

type blockingCNIManager struct {
	mu           sync.Mutex
	addStarted   chan string
	addDone      chan error
	addHasDeadln bool
	addCtxErr    error
	delBlock     bool
	delReturnErr error
	delCalls     int
	delIDs       []string
	delUnbounded int
}

func (b *blockingCNIManager) NetNSName(sandboxID string) string {
	return "e2b-" + util.ShortID(sandboxID)
}

func (b *blockingCNIManager) Add(ctx context.Context, sandboxID string, _ *runtime.PodSandboxConfig) (*util.CNIRecord, error) {
	_, hasDeadline := ctx.Deadline()
	b.mu.Lock()
	b.addHasDeadln = hasDeadline
	b.mu.Unlock()
	if b.addStarted != nil {
		select {
		case b.addStarted <- sandboxID:
		default:
		}
	}
	<-ctx.Done()
	err := ctx.Err()
	b.mu.Lock()
	b.addCtxErr = err
	b.mu.Unlock()
	if b.addDone != nil {
		select {
		case b.addDone <- err:
		default:
		}
	}
	return nil, err
}

func (b *blockingCNIManager) Del(ctx context.Context, rec *util.CNIRecord, _ *runtime.PodSandboxConfig) error {
	_, hasDeadline := ctx.Deadline()
	b.mu.Lock()
	b.delCalls++
	if !hasDeadline {
		b.delUnbounded++
	}
	if rec != nil {
		b.delIDs = append(b.delIDs, rec.SandboxID)
	}
	block, err := b.delBlock, b.delReturnErr
	b.mu.Unlock()
	if block {
		<-ctx.Done()
		if err == nil {
			err = ctx.Err()
		}
	}
	return err
}

// Stopping the pool must cancel an in-flight hung warm ADD promptly instead of waiting on cniPoolWG.Wait(), and keep
// its pending mark so an in-flight orphan netns scan does not remove the disk netns before next startup cleanup.
func TestStopCNIPoolCancelsHungWarmAdd(t *testing.T) {
	cni := &blockingCNIManager{addStarted: make(chan string, 1)}
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.cniConfig.Enabled, e.cniManager, e.cniTimeout = true, cni, 10*time.Second

	e.startCNIPool(2)
	var warmID string
	select {
	case warmID = <-cni.addStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("warm ADD did not start")
	}
	netnsName := cni.NetNSName(warmID)
	if !e.isPendingNetNS(netnsName) {
		t.Fatalf("netns %s should be pending while warm ADD is in flight", netnsName)
	}

	start := time.Now()
	e.stopCNIPool()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stopCNIPool took %v, want prompt cancel well below %v", elapsed, e.cniTimeout)
	}

	cni.mu.Lock()
	hasDeadline, ctxErr, delCalls := cni.addHasDeadln, cni.addCtxErr, cni.delCalls
	cni.mu.Unlock()
	if !hasDeadline || !errors.Is(ctxErr, context.Canceled) || delCalls != 0 {
		t.Errorf("deadline=%v ctxErr=%v delCalls=%d; want true, Canceled, 0", hasDeadline, ctxErr, delCalls)
	}
	if !e.isPendingNetNS(netnsName) {
		t.Errorf("netns %s lost pending protection after shutdown cancel", netnsName)
	}
	if e.acquireCNIFromPool() != nil {
		t.Error("acquireCNIFromPool after stop returned non-nil")
	}
	e.stopCNIPool() // idempotent second call
}

// Without stopCNIPool, a hung warm ADD still times out on its per-attempt deadline and clears pending after rollback.
func TestWarmCNIPoolEntryTimesOutHungAdd(t *testing.T) {
	cni := &blockingCNIManager{addStarted: make(chan string, 1)}
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.cniConfig.Enabled, e.cniManager, e.cniTimeout = true, cni, 60*time.Millisecond
	e.cniPoolCtx, e.cniPoolCancel = context.WithCancel(context.Background())
	defer e.cniPoolCancel()

	start := time.Now()
	rec, err := e.warmCNIPoolEntry()
	if time.Since(start) > time.Second || rec != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("warmCNIPoolEntry() = (%+v, %v) in %v, want (nil, DeadlineExceeded)", rec, err, time.Since(start))
	}
	if name := cni.NetNSName(<-cni.addStarted); e.isPendingNetNS(name) {
		t.Fatalf("netns %s remained pending after warm ADD timeout", name)
	}

	loopCNI := &blockingCNIManager{addDone: make(chan error, 1)}
	e2 := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e2.cniConfig.Enabled, e2.cniManager, e2.cniTimeout = true, loopCNI, 60*time.Millisecond
	e2.startCNIPool(1)
	select {
	case <-loopCNI.addDone:
	case <-time.After(time.Second):
		e2.stopCNIPool()
		t.Fatal("warm loop stayed wedged past cniTimeout")
	}
	stopStart := time.Now()
	e2.stopCNIPool()
	if elapsed := time.Since(stopStart); elapsed > 500*time.Millisecond {
		t.Fatalf("stopCNIPool during retry backoff took %v, want prompt return", elapsed)
	}
}

// Draining stops on the first DEL timeout and keeps remaining entries protected as pending and on disk for next start.
func TestStopCNIPoolStopsDrainOnDelTimeoutAndLeavesRestForStartup(t *testing.T) {
	netnsDir := t.TempDir()
	ids := []string{"pool00000001", "pool00000002", "pool00000003"}
	cni := &blockingCNIManager{delBlock: true}
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.cniConfig = util.CNIConfig{Enabled: true, NetNSDir: netnsDir, NetNSPrefix: "e2b-"}
	e.cniManager, e.cniTimeout = cni, 80*time.Millisecond
	e.cniPoolCtx, e.cniPoolCancel = context.WithCancel(context.Background())
	e.cniPoolReady = make(chan *util.CNIRecord, len(ids))

	for _, id := range ids {
		name := "e2b-" + id
		path := filepath.Join(netnsDir, name)
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		e.markPendingNetNS(name)
		e.cniPoolReady <- &util.CNIRecord{SandboxID: id, NetNSName: name, NetNSPath: path}
	}

	e.stopCNIPool()
	e.stopCNIPool() // idempotent repeat must not issue more DELs

	cni.mu.Lock()
	delCalls, delIDs, unbounded := cni.delCalls, append([]string(nil), cni.delIDs...), cni.delUnbounded
	cni.mu.Unlock()
	if delCalls != 1 || unbounded != 0 || !reflect.DeepEqual(delIDs, []string{"pool00000001"}) {
		t.Fatalf("DEL calls=%d unbounded=%d IDs=%v; want 1, 0, [pool00000001]", delCalls, unbounded, delIDs)
	}
	if e.acquireCNIFromPool() != nil {
		t.Fatal("acquireCNIFromPool returned non-nil after stopCNIPool")
	}
	if e.isPendingNetNS("e2b-pool00000001") {
		t.Error("drained entry e2b-pool00000001 remained pending")
	}
	for _, id := range ids[1:] {
		name := "e2b-" + id
		if !e.isPendingNetNS(name) {
			t.Errorf("abandoned entry %s lost pending protection", name)
		}
		if _, err := os.Stat(filepath.Join(netnsDir, name)); err != nil {
			t.Errorf("remaining netns %s missing on disk: %v", name, err)
		}
	}

	nextCNI := &fakeCNIManager{}
	next := &Engine{cniConfig: util.CNIConfig{NetNSDir: netnsDir, NetNSPrefix: "e2b-"}, cniManager: nextCNI, stateStore: newTestStateStore(t)}
	next.cleanupStaleCNIPool()
	got := map[string]bool{}
	for _, id := range nextCNI.delIDs {
		got[id] = true
	}
	for _, id := range ids[1:] {
		if !got[id] {
			t.Errorf("next startup cleanupStaleCNIPool missed %s (delIDs=%v)", id, nextCNI.delIDs)
		}
	}
}

// Non-timeout DEL errors continue draining remaining entries; stopCNIPool is also a safe no-op unstarted and idempotent.
func TestStopCNIPoolNonTimeoutErrorAndIdempotency(t *testing.T) {
	unstarted := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	unstarted.stopCNIPool()
	unstarted.stopCNIPool()

	cni := &blockingCNIManager{delReturnErr: errors.New("bridge plugin failed")}
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	e.cniConfig.Enabled, e.cniManager = true, cni
	e.cniPoolCtx, e.cniPoolCancel = context.WithCancel(context.Background())
	e.cniPoolReady = make(chan *util.CNIRecord, 3)
	for _, id := range []string{"pool00000001", "pool00000002", "pool00000003"} {
		e.markPendingNetNS("e2b-" + id)
		e.cniPoolReady <- &util.CNIRecord{SandboxID: id, NetNSName: "e2b-" + id}
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); e.stopCNIPool() }()
	}
	wg.Wait()
	e.stopCNIPool()

	cni.mu.Lock()
	delCalls := cni.delCalls
	cni.mu.Unlock()
	if delCalls != 3 {
		t.Fatalf("DEL calls = %d, want 3 across non-timeout drain and concurrent/repeated stop", delCalls)
	}
}
