package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockedStateWrite struct {
	data    []byte
	release chan error
}

// Blocks each real atomic write until the test allows it to complete. Pending
// saves must neither block other state mutations nor return success early.
func blockStateWrites(t *testing.T, store *JSONStateStore) <-chan blockedStateWrite {
	t.Helper()
	writes := make(chan blockedStateWrite, 100)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	write := store.writeSnapshot
	store.writeSnapshot = func(data []byte) error {
		gate := blockedStateWrite{data: append([]byte(nil), data...), release: make(chan error, 1)}
		writes <- gate
		select {
		case err := <-gate.release:
			if err != nil {
				return err
			}
			return write(data)
		case <-stop:
			return errors.New("test finished")
		}
	}
	return writes
}

func awaitStateWrite(t *testing.T, writes <-chan blockedStateWrite) blockedStateWrite {
	t.Helper()
	select {
	case w := <-writes:
		return w
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot writer did not start")
		return blockedStateWrite{}
	}
}

func awaitStateResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("state operation did not complete")
		return nil
	}
}

// e2bSection 从 persistedState 的 "e2b" section 里取出一个子键，兼容 json.RawMessage 与已展开的 map[string]any。
func e2bSection[T any](t *testing.T, s persistedState, key string) T {
	t.Helper()
	var out T
	sec, ok := s.Sections["e2b"]
	if !ok || sec == nil {
		return out
	}
	var val any
	switch cur := sec.(type) {
	case map[string]any:
		val, ok = cur[key]
		if !ok {
			return out
		}
	case json.RawMessage:
		var children map[string]json.RawMessage
		if err := json.Unmarshal(cur, &children); err != nil {
			t.Fatalf("decode e2b section: %v", err)
		}
		val, ok = children[key]
		if !ok {
			return out
		}
	default:
		t.Fatalf("unexpected e2b section type %T", sec)
	}
	if err := decodeEntryInto("e2b."+key, val, &out); err != nil {
		t.Fatalf("decode e2b.%s: %v", key, err)
	}
	return out
}

func awaitStateMutation(t *testing.T, store *JSONStateStore, ready func(persistedState) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if store.mu.TryLock() {
			ok := ready(store.state)
			store.mu.Unlock()
			if ok {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("state mutations remained blocked behind snapshot I/O")
}

func TestStateStoreConcurrentSavesShareFlush(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)
	firstDone := make(chan error, 1)
	go func() { firstDone <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "first"}) }()
	first := awaitStateWrite(t, writes)

	done := make(chan error, 49)
	for i := 0; i < 49; i++ {
		go func(i int) {
			done <- store.SaveRoute(RouteRecord{Kind: "pod", ID: fmt.Sprint(i)})
		}(i)
	}
	awaitStateMutation(t, store, func(s persistedState) bool { return len(s.Routes) == 50 })
	select {
	case err := <-done:
		t.Fatalf("save returned before its snapshot was written: %v", err)
	default:
	}
	first.release <- nil
	second := awaitStateWrite(t, writes)
	// The first caller must not wait for later batches to drain.
	if err := awaitStateResult(t, firstDone); err != nil {
		t.Fatal(err)
	}
	var snapshot persistedState
	if err := json.Unmarshal(second.data, &snapshot); err != nil || len(snapshot.Routes) != 50 {
		t.Fatalf("pending callers did not share a complete snapshot: routes=%d err=%v", len(snapshot.Routes), err)
	}
	select {
	case err := <-done:
		t.Fatalf("save returned before its own batch completed: %v", err)
	default:
	}
	second.release <- nil
	for i := 0; i < 49; i++ {
		if err := awaitStateResult(t, done); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-writes:
		t.Fatal("50 concurrent saves required more than two snapshot writes")
	default:
	}
	reopened, err := NewJSONStateStore(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	routes, err := reopened.LoadRoutes()
	if err != nil || len(routes) != 50 {
		t.Fatalf("recovery lost completed writes: routes=%d err=%v", len(routes), err)
	}
}

func TestStateStoreBatchFailureAndRetry(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)
	firstDone := make(chan error, 1)
	go func() { firstDone <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "first"}) }()
	first := awaitStateWrite(t, writes)
	done := make(chan error, 5)
	for i := 0; i < 5; i++ {
		go func(i int) { done <- store.SaveBackendState(fmt.Sprintf("probe_image_%d", i), i) }(i)
	}
	awaitStateMutation(t, store, func(s persistedState) bool { return len(s.Sections) == 5 })
	first.release <- nil
	failed := awaitStateWrite(t, writes)
	if err := awaitStateResult(t, firstDone); err != nil {
		t.Fatal(err)
	}
	diskErr := errors.New("simulated sync failure")
	failed.release <- diskErr
	for i := 0; i < 5; i++ {
		if err := awaitStateResult(t, done); !errors.Is(err, diskErr) {
			t.Fatalf("batch caller received %v, want sync failure", err)
		}
	}
	go func() { firstDone <- store.SaveBackendState("e2b.images", []string{"retry"}) }()
	retry := awaitStateWrite(t, writes)
	retry.release <- nil
	if err := awaitStateResult(t, firstDone); err != nil {
		t.Fatal(err)
	}
}

func TestStateStoreLazySaveReturnsBeforeFlush(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)

	done := make(chan error, 1)
	go func() { done <- store.SaveBackendStateLazy("cube.pods", map[string]any{"a": 1}) }()
	first := awaitStateWrite(t, writes)
	if err := awaitStateResult(t, done); err != nil {
		t.Fatalf("lazy save should return before disk sync: %v", err)
	}

	syncDone := make(chan error, 1)
	go func() { syncDone <- store.Sync() }()
	select {
	case err := <-syncDone:
		t.Fatalf("Sync returned before flush finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	first.release <- nil
	if err := awaitStateResult(t, syncDone); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	ok, err := store.LoadBackendState("cube.pods", &got)
	if err != nil || !ok || got["a"] != float64(1) {
		t.Fatalf("LoadBackendState after Sync = ok=%v err=%v got=%v", ok, err, got)
	}
}

func TestStateStoreDeleteDuringFlushDoesNotResurrect(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)
	firstDone := make(chan error, 1)
	go func() { firstDone <- store.SaveBackendState("e2b.pods", []map[string]any{{"sandbox_id": "deleted"}}) }()
	first := awaitStateWrite(t, writes)
	deleteDone := make(chan error, 1)
	go func() { deleteDone <- store.DeleteBackendState("e2b.pods") }()
	awaitStateMutation(t, store, func(s persistedState) bool { return len(e2bSection[[]map[string]any](t, s, "pods")) == 0 })
	first.release <- nil
	second := awaitStateWrite(t, writes)
	second.release <- nil
	if err := awaitStateResult(t, firstDone); err != nil {
		t.Fatal(err)
	}
	if err := awaitStateResult(t, deleteDone); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	var saved persistedState
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if pods := e2bSection[[]map[string]any](t, saved, "pods"); len(pods) != 0 {
		t.Fatalf("deleted pod resurrected: pods=%v", pods)
	}
}

func TestStateStoreConcurrentPodRouteRecovery(t *testing.T) {
	store := newStateStoreTestStore(t)
	var writes atomic.Int64
	write := store.writeSnapshot
	store.writeSnapshot = func(data []byte) error {
		writes.Add(1)
		return write(data)
	}
	runConcurrentStateSaves(t, store, 50)
	if writes.Load() >= 50 {
		t.Fatalf("100 concurrent mutations were not coalesced: writes=%d", writes.Load())
	}
	t.Logf("100 mutations persisted in %d atomic snapshot writes", writes.Load())
}

func TestStateStorePodStateAndRoutesShareSnapshot(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)
	done := make(chan error, 1)
	go func() {
		done <- store.SaveBackendStateWithPodRoutes("agentenv.pods", []string{"pod-1"}, EngineTypeAgentENV, []string{"pod-1"})
	}()
	write := awaitStateWrite(t, writes)
	var saved persistedState
	if err := json.Unmarshal(write.data, &saved); err != nil {
		t.Fatal(err)
	}
	rawAgentEnv, _ := saved.Sections["agentenv"].(json.RawMessage)
	if len(rawAgentEnv) == 0 || len(saved.Routes) != 1 || saved.Routes[0].ID != "pod-1" {
		t.Fatalf("同一快照缺少 Pod 状态或路由：%+v", saved)
	}
	select {
	case err := <-done:
		t.Fatalf("快照落盘前返回：%v", err)
	default:
	}
	write.release <- nil
	if err := awaitStateResult(t, done); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewJSONStateStore(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	var pods []string
	if found, err := reopened.LoadBackendState("agentenv.pods", &pods); err != nil || !found || len(pods) != 1 || pods[0] != "pod-1" {
		t.Fatalf("重启后 Pod 状态错误：%v，存在=%t，错误=%v", pods, found, err)
	}
	routes, err := reopened.LoadRoutes()
	if err != nil || len(routes) != 1 || routes[0].ID != "pod-1" || routes[0].Engine != EngineTypeAgentENV {
		t.Fatalf("重启后路由错误：%+v，错误=%v", routes, err)
	}
}

func TestStateStoreFailedPodSnapshotKeepsNewerRoutes(t *testing.T) {
	store := newStateStoreTestStore(t)
	if err := store.SaveBackendState("agentenv.pods", []string{"original"}); err != nil {
		t.Fatal(err)
	}
	writes := blockStateWrites(t, store)
	done := make(chan error, 1)
	go func() {
		done <- store.SaveBackendStateWithPodRoutes("agentenv.pods", []string{"pod-1", "pod-2"}, EngineTypeAgentENV, []string{"pod-1", "pod-2"})
	}()
	failed := awaitStateWrite(t, writes)

	later := make(chan error, 1)
	go func() {
		later <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "pod-2", Engine: EngineTypeE2B})
	}()
	awaitStateMutation(t, store, func(state persistedState) bool {
		for _, route := range state.Routes {
			if route.ID == "pod-2" && route.Engine == EngineTypeE2B {
				return true
			}
		}
		return false
	})
	wantErr := errors.New("写盘失败")
	failed.release <- wantErr
	if err := awaitStateResult(t, done); !errors.Is(err, wantErr) {
		t.Fatalf("合并提交错误 = %v，期望 %v", err, wantErr)
	}
	next := awaitStateWrite(t, writes)
	var saved persistedState
	if err := json.Unmarshal(next.data, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Routes) != 1 || saved.Routes[0].ID != "pod-2" || saved.Routes[0].Engine != EngineTypeE2B {
		t.Fatalf("下一批快照未保留后续路由：%+v", saved.Routes)
	}
	var section struct {
		Pods []string `json:"pods"`
	}
	rawAgentEnv, _ := saved.Sections["agentenv"].(json.RawMessage)
	if err := json.Unmarshal(rawAgentEnv, &section); err != nil || len(section.Pods) != 1 || section.Pods[0] != "original" {
		t.Fatalf("下一批快照带入失败的 Pod 状态：%+v，错误=%v", section, err)
	}
	next.release <- nil
	if err := awaitStateResult(t, later); err != nil {
		t.Fatal(err)
	}
}

type stateProbeTiming struct {
	pod, route time.Duration
}

func runConcurrentStateSaves(t *testing.T, store *JSONStateStore, count int) ([]stateProbeTiming, time.Duration) {
	t.Helper()
	start := make(chan struct{})
	errs := make(chan error, count)
	timings := make([]stateProbeTiming, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("state-probe-%03d", i)
			started := time.Now()
			if err := upsertE2BPodForTest(store, map[string]any{
				"sandbox_id": id, "e2b_sandbox_id": id, "state": 0,
				"envd_access_token": "secret-test-token",
			}); err != nil {
				errs <- err
				return
			}
			timings[i].pod = time.Since(started)
			started = time.Now()
			err := store.SaveRoute(RouteRecord{Kind: "pod", ID: id, Engine: EngineTypeE2B})
			timings[i].route = time.Since(started)
			errs <- err
		}(i)
	}
	started := time.Now()
	close(start)
	wg.Wait()
	wall := time.Since(started)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	var saved persistedState
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	savedPods := e2bSection[[]map[string]any](t, saved, "pods")
	if len(saved.Routes) != count || len(savedPods) != count {
		t.Fatalf("persisted routes=%d pods=%d, want %d each", len(saved.Routes), len(savedPods), count)
	}
	ids := make(map[string]bool, count)
	for _, p := range savedPods {
		if id, ok := p["sandbox_id"].(string); ok {
			ids[id] = true
		}
	}
	for _, r := range saved.Routes {
		if !ids[r.ID] {
			t.Fatalf("route %s has no persisted pod", r.ID)
		}
	}
	return timings, wall
}

// upsertE2BPodForTest 使用 UpdateBackendState 原地合批更新，无需外部互斥锁。
func upsertE2BPodForTest(store *JSONStateStore, pod map[string]any) error {
	return UpdateBackendState(store, "e2b.pods", func(pods *[]map[string]any) (bool, error) {
		*pods = append(*pods, pod)
		return true, nil
	})
}

func TestStateStoreUpdateBackendStateCoalescesConcurrentWrites(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- upsertE2BPodForTest(store, map[string]any{"sandbox_id": "first"})
	}()
	first := awaitStateWrite(t, writes)

	done := make(chan error, 49)
	for i := 0; i < 49; i++ {
		go func(i int) {
			done <- upsertE2BPodForTest(store, map[string]any{"sandbox_id": fmt.Sprintf("p-%d", i)})
		}(i)
	}
	awaitStateMutation(t, store, func(s persistedState) bool {
		return len(e2bSection[[]map[string]any](t, s, "pods")) == 50
	})
	select {
	case err := <-done:
		t.Fatalf("update returned before its snapshot was written: %v", err)
	default:
	}

	first.release <- nil
	second := awaitStateWrite(t, writes)
	if err := awaitStateResult(t, firstDone); err != nil {
		t.Fatal(err)
	}
	var snapshot persistedState
	if err := json.Unmarshal(second.data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if pods := e2bSection[[]map[string]any](t, snapshot, "pods"); len(pods) != 50 {
		t.Fatalf("pending updates did not share a complete snapshot: pods=%d", len(pods))
	}
	select {
	case err := <-done:
		t.Fatalf("update returned before its own batch completed: %v", err)
	default:
	}
	second.release <- nil
	for i := 0; i < 49; i++ {
		if err := awaitStateResult(t, done); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-writes:
		t.Fatal("50 concurrent updates required more than two snapshot writes")
	default:
	}

	reopened, err := NewJSONStateStore(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	var pods []map[string]any
	if ok, err := reopened.LoadBackendState("e2b.pods", &pods); err != nil || !ok || len(pods) != 50 {
		t.Fatalf("reopened pods = (ok=%v, err=%v, len=%d), want 50", ok, err, len(pods))
	}
}

func TestStateStoreUpdateBackendStateNoOpSkipsFlush(t *testing.T) {
	store := newStateStoreTestStore(t)
	var writes atomic.Int64
	write := store.writeSnapshot
	store.writeSnapshot = func(data []byte) error {
		writes.Add(1)
		return write(data)
	}
	if err := UpdateBackendState(store, "e2b.pods", func(pods *[]map[string]any) (bool, error) {
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 0 {
		t.Fatalf("no-op update flushed %d times", writes.Load())
	}
	if _, exists := store.state.Sections["e2b"]; exists {
		t.Fatalf("no-op update created empty section: %+v", store.state.Sections)
	}
}

func TestStateStoreUpdateBackendStateInteropAndLegacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"e2b":{"pods":[{"sandbox_id":"old"}],"images":["img-1"]},"legacy":{"k":"v"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewJSONStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	type podItem struct {
		SandboxID string `json:"sandbox_id"`
	}
	if err := UpdateBackendState(store, "e2b.pods", func(pods *[]podItem) (bool, error) {
		*pods = append(*pods, podItem{SandboxID: "new"})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify in-memory node was replaced in-place with *[]podItem while sibling stays json.RawMessage.
	children := store.state.Sections["e2b"].(map[string]any)
	if _, ok := children["pods"].(*[]podItem); !ok {
		t.Fatalf("expected e2b.pods to be replaced with *[]podItem, got %T", children["pods"])
	}
	if _, ok := children["images"].(json.RawMessage); !ok {
		t.Fatalf("expected untouched sibling e2b.images to remain json.RawMessage, got %T", children["images"])
	}

	// Cross-type LoadBackendState returns an isolated copy.
	var asMaps []map[string]any
	if ok, err := store.LoadBackendState("e2b.pods", &asMaps); err != nil || !ok || len(asMaps) != 2 {
		t.Fatalf("LoadBackendState cross-type = (ok=%v, err=%v, pods=%+v)", ok, err, asMaps)
	}
	asMaps[0]["sandbox_id"] = "mutated"
	var asTyped []podItem
	if ok, err := store.LoadBackendState("e2b.pods", &asTyped); err != nil || !ok || asTyped[0].SandboxID != "old" {
		t.Fatalf("LoadBackendState did not isolate copy: ok=%v err=%v pods=%+v", ok, err, asTyped)
	}

	// Cross-type UpdateBackendState works without panic.
	if err := UpdateBackendState(store, "e2b.pods", func(pods *[]map[string]any) (bool, error) {
		*pods = append(*pods, map[string]any{"sandbox_id": "cross"})
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Sibling and unknown sections remain intact.
	var images []string
	if ok, err := store.LoadBackendState("e2b.images", &images); err != nil || !ok || len(images) != 1 || images[0] != "img-1" {
		t.Fatalf("sibling images lost: ok=%v err=%v images=%v", ok, err, images)
	}
	var legacy map[string]string
	if ok, err := store.LoadBackendState("legacy", &legacy); err != nil || !ok || legacy["k"] != "v" {
		t.Fatalf("legacy section lost: ok=%v err=%v legacy=%v", ok, err, legacy)
	}

	// SaveBackendState followed by UpdateBackendState and DeleteBackendState stays consistent.
	if err := store.SaveBackendState("e2b.pods", []podItem{{SandboxID: "reset"}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.LoadBackendState("e2b.pods", &asTyped); err != nil || !ok || len(asTyped) != 1 || asTyped[0].SandboxID != "reset" {
		t.Fatalf("after SaveBackendState: ok=%v err=%v pods=%+v", ok, err, asTyped)
	}
	if err := store.DeleteBackendState("e2b.pods"); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.LoadBackendState("e2b.pods", &asTyped); err != nil || ok {
		t.Fatalf("after DeleteBackendState: ok=%v err=%v pods=%+v", ok, err, asTyped)
	}
}
