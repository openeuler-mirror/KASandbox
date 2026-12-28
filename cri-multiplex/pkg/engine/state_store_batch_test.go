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

func deleteStringForTest(store *JSONStateStore, path, target string) error {
	return deleteStringWithEnterHookForTest(store, path, target, nil)
}

func deleteStringWithEnterHookForTest(store *JSONStateStore, path, target string, entered chan<- struct{}) error {
	return UpdateBackendState(store, path, func(values *[]string) (bool, error) {
		if entered != nil {
			close(entered)
		}
		out := (*values)[:0]
		changed := false
		for _, v := range *values {
			if v == target {
				changed = true
				continue
			}
			out = append(out, v)
		}
		if !changed {
			return false, nil
		}
		clear((*values)[len(out):])
		*values = out
		return true, nil
	})
}

// awaitUpdateEnteredWait waits until mutate has started, then acquires and releases
// store.mu to prove UpdateBackendState has exited mutate, finished syncIfDirtyLocked's
// branch checks, and released the lock to block on the batch channel.
func awaitUpdateEnteredWait(t *testing.T, store *JSONStateStore, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("UpdateBackendState did not enter mutate")
	}
	store.mu.Lock()
	store.mu.Unlock()
}

func TestStateStoreUpdateBackendStateNoOpFlushesAfterFailedWrite(t *testing.T) {
	store := newStateStoreTestStore(t)
	if err := store.SaveBackendState("e2b.images", []string{"img-a", "img-b"}); err != nil {
		t.Fatal(err)
	}
	writes := blockStateWrites(t, store)

	// First delete mutates memory and fails to persist; disk still has img-a.
	done := make(chan error, 1)
	go func() { done <- deleteStringForTest(store, "e2b.images", "img-a") }()
	w1 := awaitStateWrite(t, writes)
	errFirst := errors.New("ENOSPC 1")
	w1.release <- errFirst
	if err := awaitStateResult(t, done); !errors.Is(err, errFirst) {
		t.Fatalf("first delete err = %v, want %v", err, errFirst)
	}

	// Retry sees changed=false in memory, must still flush and surface write error.
	go func() { done <- deleteStringForTest(store, "e2b.images", "img-a") }()
	w2 := awaitStateWrite(t, writes)
	errSecond := errors.New("ENOSPC 2")
	w2.release <- errSecond
	if err := awaitStateResult(t, done); !errors.Is(err, errSecond) {
		t.Fatalf("second no-op retry err = %v, want %v", err, errSecond)
	}

	// Once disk recovers, no-op retry flushes and persists the deletion.
	go func() { done <- deleteStringForTest(store, "e2b.images", "img-a") }()
	w3 := awaitStateWrite(t, writes)
	w3.release <- nil
	if err := awaitStateResult(t, done); err != nil {
		t.Fatalf("recovery no-op retry err = %v", err)
	}

	reopened, err := NewJSONStateStore(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	var images []string
	if ok, err := reopened.LoadBackendState("e2b.images", &images); err != nil || !ok || len(images) != 1 || images[0] != "img-b" {
		t.Fatalf("reopened images = (ok=%v, err=%v, images=%v), want [img-b]", ok, err, images)
	}

	// Store is clean again: subsequent no-op skips flush completely.
	go func() { done <- deleteStringForTest(store, "e2b.images", "img-a") }()
	if err := awaitStateResult(t, done); err != nil {
		t.Fatalf("clean no-op retry err = %v", err)
	}
	select {
	case <-writes:
		t.Fatal("clean no-op triggered an unexpected snapshot write")
	default:
	}
}

func TestStateStoreUpdateBackendStateNoOpWaitsForInflightAndPending(t *testing.T) {
	t.Run("inflight_success", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		if err := store.SaveBackendState("e2b.images", []string{"img-a"}); err != nil {
			t.Fatal(err)
		}
		writes := blockStateWrites(t, store)

		firstDone := make(chan error, 1)
		go func() { firstDone <- deleteStringForTest(store, "e2b.images", "img-a") }()
		w1 := awaitStateWrite(t, writes)

		entered := make(chan struct{})
		secondDone := make(chan error, 1)
		go func() { secondDone <- deleteStringWithEnterHookForTest(store, "e2b.images", "img-a", entered) }()
		awaitUpdateEnteredWait(t, store, entered)
		select {
		case err := <-secondDone:
			t.Fatalf("concurrent no-op returned before inflight write finished: %v", err)
		default:
		}

		w1.release <- nil
		if err := awaitStateResult(t, firstDone); err != nil {
			t.Fatal(err)
		}
		if err := awaitStateResult(t, secondDone); err != nil {
			t.Fatal(err)
		}
		select {
		case <-writes:
			t.Fatal("concurrent no-op triggered a redundant snapshot write")
		default:
		}
	})

	t.Run("inflight_error_propagated", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		if err := store.SaveBackendState("e2b.images", []string{"img-a"}); err != nil {
			t.Fatal(err)
		}
		writes := blockStateWrites(t, store)

		firstDone := make(chan error, 1)
		go func() { firstDone <- deleteStringForTest(store, "e2b.images", "img-a") }()
		w1 := awaitStateWrite(t, writes)

		entered := make(chan struct{})
		secondDone := make(chan error, 1)
		go func() { secondDone <- deleteStringWithEnterHookForTest(store, "e2b.images", "img-a", entered) }()
		awaitUpdateEnteredWait(t, store, entered)
		select {
		case err := <-secondDone:
			t.Fatalf("concurrent no-op returned before inflight write finished: %v", err)
		default:
		}

		diskErr := errors.New("inflight failure")
		w1.release <- diskErr
		if err := awaitStateResult(t, firstDone); !errors.Is(err, diskErr) {
			t.Fatalf("first err = %v, want %v", err, diskErr)
		}
		if err := awaitStateResult(t, secondDone); !errors.Is(err, diskErr) {
			t.Fatalf("second err = %v, want %v", err, diskErr)
		}
	})

	t.Run("pending", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		if err := store.SaveBackendState("e2b.images", []string{"img-a"}); err != nil {
			t.Fatal(err)
		}
		writes := blockStateWrites(t, store)

		holdDone := make(chan error, 1)
		go func() { holdDone <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "hold"}) }()
		w1 := awaitStateWrite(t, writes)

		firstDone := make(chan error, 1)
		go func() { firstDone <- deleteStringForTest(store, "e2b.images", "img-a") }()
		awaitStateMutation(t, store, func(s persistedState) bool {
			return len(e2bSection[[]string](t, s, "images")) == 0
		})

		entered := make(chan struct{})
		secondDone := make(chan error, 1)
		go func() { secondDone <- deleteStringWithEnterHookForTest(store, "e2b.images", "img-a", entered) }()
		awaitUpdateEnteredWait(t, store, entered)
		select {
		case err := <-secondDone:
			t.Fatalf("no-op returned before pending batch started: %v", err)
		default:
		}

		w1.release <- nil
		w2 := awaitStateWrite(t, writes)
		if err := awaitStateResult(t, holdDone); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-secondDone:
			t.Fatalf("no-op returned when prior inflight batch finished instead of waiting for pending batch: %v", err)
		default:
		}

		w2.release <- nil
		if err := awaitStateResult(t, firstDone); err != nil {
			t.Fatal(err)
		}
		if err := awaitStateResult(t, secondDone); err != nil {
			t.Fatal(err)
		}
		select {
		case <-writes:
			t.Fatal("pending no-op triggered an unexpected third snapshot write")
		default:
		}
	})

	t.Run("pending_error_propagated", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		if err := store.SaveBackendState("e2b.images", []string{"img-a"}); err != nil {
			t.Fatal(err)
		}
		writes := blockStateWrites(t, store)

		holdDone := make(chan error, 1)
		go func() { holdDone <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "hold"}) }()
		w1 := awaitStateWrite(t, writes)

		firstDone := make(chan error, 1)
		go func() { firstDone <- deleteStringForTest(store, "e2b.images", "img-a") }()
		awaitStateMutation(t, store, func(s persistedState) bool {
			return len(e2bSection[[]string](t, s, "images")) == 0
		})

		entered := make(chan struct{})
		secondDone := make(chan error, 1)
		go func() { secondDone <- deleteStringWithEnterHookForTest(store, "e2b.images", "img-a", entered) }()
		awaitUpdateEnteredWait(t, store, entered)

		w1.release <- nil
		w2 := awaitStateWrite(t, writes)
		if err := awaitStateResult(t, holdDone); err != nil {
			t.Fatal(err)
		}

		// Failing w2 with a distinct error proves secondDone waited for the pending
		// batch w2 instead of returning when the prior inflight batch w1 succeeded.
		pendingErr := errors.New("pending batch failed")
		w2.release <- pendingErr
		if err := awaitStateResult(t, firstDone); !errors.Is(err, pendingErr) {
			t.Fatalf("first err = %v, want %v", err, pendingErr)
		}
		if err := awaitStateResult(t, secondDone); !errors.Is(err, pendingErr) {
			t.Fatalf("second err = %v, want %v", err, pendingErr)
		}
		select {
		case <-writes:
			t.Fatal("pending no-op triggered an unexpected third snapshot write")
		default:
		}
	})
}

func TestStateStoreDeleteBackendStateNoOpRetriesAndWaits(t *testing.T) {
	cases := []struct {
		name      string
		seed      map[string]any
		delPath   string
		checkPath string
	}{
		{
			name:      "top_level_section",
			seed:      map[string]any{"legacy": map[string]string{"k": "v"}},
			delPath:   "legacy",
			checkPath: "legacy",
		},
		{
			name:      "nested_emptying_section",
			seed:      map[string]any{"sec.only": "val"},
			delPath:   "sec.only",
			checkPath: "sec.only",
		},
		{
			name:      "nested_with_sibling",
			seed:      map[string]any{"sec.a": "1", "sec.b": "2"},
			delPath:   "sec.a",
			checkPath: "sec.a",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Phase 1: deterministic sequential failure -> no-op retry persists deletion.
			store := newStateStoreTestStore(t)
			for k, v := range tc.seed {
				if err := store.SaveBackendState(k, v); err != nil {
					t.Fatal(err)
				}
			}
			writes := blockStateWrites(t, store)

			d1 := make(chan error, 1)
			go func() { d1 <- store.DeleteBackendState(tc.delPath) }()
			w1 := awaitStateWrite(t, writes)
			diskErr := errors.New("delete sync failed")
			w1.release <- diskErr
			if err := awaitStateResult(t, d1); !errors.Is(err, diskErr) {
				t.Fatalf("d1 err = %v, want %v", err, diskErr)
			}

			// Retry on already-deleted in-memory entry must flush and persist.
			go func() { d1 <- store.DeleteBackendState(tc.delPath) }()
			w2 := awaitStateWrite(t, writes)
			w2.release <- nil
			if err := awaitStateResult(t, d1); err != nil {
				t.Fatalf("retry DeleteBackendState err = %v", err)
			}

			reopened, err := NewJSONStateStore(filepath.Dir(store.path))
			if err != nil {
				t.Fatal(err)
			}
			var got any
			if ok, err := reopened.LoadBackendState(tc.checkPath, &got); err != nil || ok {
				t.Fatalf("reopened %s = (ok=%v, err=%v, got=%v), want absent", tc.checkPath, ok, err, got)
			}
			if tc.name == "nested_with_sibling" {
				var sib string
				if ok, err := reopened.LoadBackendState("sec.b", &sib); err != nil || !ok || sib != "2" {
					t.Fatalf("sibling sec.b = (ok=%v, err=%v, sib=%q), want 2", ok, err, sib)
				}
			}

			// Phase 2: concurrent delete waits on inflight write (released with nil so slow
			// scheduling of d2 cannot hang waiting on a second write).
			store2 := newStateStoreTestStore(t)
			for k, v := range tc.seed {
				if err := store2.SaveBackendState(k, v); err != nil {
					t.Fatal(err)
				}
			}
			writes2 := blockStateWrites(t, store2)
			go func() { d1 <- store2.DeleteBackendState(tc.delPath) }()
			w3 := awaitStateWrite(t, writes2)
			d2 := make(chan error, 1)
			go func() { d2 <- store2.DeleteBackendState(tc.delPath) }()
			select {
			case err := <-d2:
				t.Fatalf("concurrent DeleteBackendState returned before inflight write finished: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			w3.release <- nil
			if err := awaitStateResult(t, d1); err != nil {
				t.Fatal(err)
			}
			if err := awaitStateResult(t, d2); err != nil {
				t.Fatal(err)
			}
			select {
			case <-writes2:
				t.Fatal("concurrent DeleteBackendState triggered a redundant snapshot write")
			default:
			}
		})
	}

	t.Run("nil_sections", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		writes := blockStateWrites(t, store)

		rDone := make(chan error, 1)
		go func() { rDone <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "r1"}) }()
		w1 := awaitStateWrite(t, writes)
		diskErr := errors.New("route sync failed")
		w1.release <- diskErr
		if err := awaitStateResult(t, rDone); !errors.Is(err, diskErr) {
			t.Fatalf("SaveRoute err = %v, want %v", err, diskErr)
		}

		// Sections is still nil, but dirty is true: DeleteBackendState must retry flush.
		dDone := make(chan error, 1)
		go func() { dDone <- store.DeleteBackendState("nonexistent") }()
		w2 := awaitStateWrite(t, writes)
		w2.release <- nil
		if err := awaitStateResult(t, dDone); err != nil {
			t.Fatalf("DeleteBackendState on nil Sections retry err = %v", err)
		}

		reopened, err := NewJSONStateStore(filepath.Dir(store.path))
		if err != nil {
			t.Fatal(err)
		}
		routes, err := reopened.LoadRoutes()
		if err != nil || len(routes) != 1 || routes[0].ID != "r1" {
			t.Fatalf("reopened routes = (err=%v, routes=%+v), want [r1]", err, routes)
		}
	})
}

func TestStateStoreDirtyWithInflightDoesNotTriggerRedundantWrite(t *testing.T) {
	store := newStateStoreTestStore(t)
	if err := store.SaveBackendState("e2b.images", []string{"img-a"}); err != nil {
		t.Fatal(err)
	}
	writes := blockStateWrites(t, store)

	done1 := make(chan error, 1)
	go func() { done1 <- deleteStringForTest(store, "e2b.images", "img-a") }()
	w1 := awaitStateWrite(t, writes)
	diskErr := errors.New("initial write failed")
	w1.release <- diskErr
	if err := awaitStateResult(t, done1); !errors.Is(err, diskErr) {
		t.Fatalf("initial delete err = %v, want %v", err, diskErr)
	}

	// Start retry 1; while it is inflight, dirty is still true and pending is nil.
	retry1 := make(chan error, 1)
	go func() { retry1 <- deleteStringForTest(store, "e2b.images", "img-a") }()
	wRetry := awaitStateWrite(t, writes)

	entered := make(chan struct{})
	retry2 := make(chan error, 1)
	syncDone := make(chan error, 1)
	go func() { retry2 <- deleteStringWithEnterHookForTest(store, "e2b.images", "img-a", entered) }()
	go func() { syncDone <- store.Sync() }()
	awaitUpdateEnteredWait(t, store, entered)

	select {
	case err := <-retry2:
		t.Fatalf("retry2 returned before inflight retry finished: %v", err)
	case err := <-syncDone:
		t.Fatalf("Sync returned before inflight retry finished: %v", err)
	default:
	}

	wRetry.release <- nil
	for name, ch := range map[string]chan error{"retry1": retry1, "retry2": retry2, "sync": syncDone} {
		if err := awaitStateResult(t, ch); err != nil {
			t.Fatalf("%s err = %v", name, err)
		}
	}
	select {
	case <-writes:
		t.Fatal("dirty && inflight triggered a redundant snapshot write")
	default:
	}
}

func TestStateStoreSyncIfDirtyDoesNotStarveUnderContinuousWrites(t *testing.T) {
	store := newStateStoreTestStore(t)
	writes := blockStateWrites(t, store)

	r1Done := make(chan error, 1)
	go func() { r1Done <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "r1"}) }()
	w1 := awaitStateWrite(t, writes)

	entered := make(chan struct{})
	noopDone := make(chan error, 1)
	go func() { noopDone <- deleteStringWithEnterHookForTest(store, "e2b.images", "absent", entered) }()
	awaitUpdateEnteredWait(t, store, entered)
	select {
	case err := <-noopDone:
		t.Fatalf("no-op returned before B1 finished: %v", err)
	default:
	}

	// Queue B2 in pending only after noopDone is deterministically waiting on B1.
	r2Done := make(chan error, 1)
	go func() { r2Done <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "r2"}) }()
	awaitStateMutation(t, store, func(s persistedState) bool { return len(s.Routes) == 2 })

	// Release B1 while keeping B2 blocked: callers waiting on B1 must return immediately.
	w1.release <- nil
	w2 := awaitStateWrite(t, writes)
	for name, ch := range map[string]chan error{"r1": r1Done, "noop": noopDone} {
		if err := awaitStateResult(t, ch); err != nil {
			t.Fatalf("%s err = %v", name, err)
		}
	}
	select {
	case err := <-r2Done:
		t.Fatalf("r2 returned before B2 finished: %v", err)
	default:
	}
	w2.release <- nil
	if err := awaitStateResult(t, r2Done); err != nil {
		t.Fatal(err)
	}
}

func TestStateStoreLazySaveFailureRetriedBySyncAndMixedBatchRollback(t *testing.T) {
	t.Run("lazy_save_failure_retried_by_sync", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		writes := blockStateWrites(t, store)

		if err := store.SaveBackendStateLazy("cube.pods", map[string]any{"k": "v"}); err != nil {
			t.Fatal(err)
		}
		w1 := awaitStateWrite(t, writes)
		err1 := errors.New("lazy write failed 1")
		w1.release <- err1

		// Wait until background flush finishes and marks store dirty.
		ready := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			store.mu.Lock()
			ready = store.inflight == nil && store.pending == nil && store.dirty
			store.mu.Unlock()
			if ready {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !ready {
			t.Fatal("timed out waiting for store to become dirty")
		}

		syncDone := make(chan error, 1)
		go func() { syncDone <- store.Sync() }()
		w2 := awaitStateWrite(t, writes)
		err2 := errors.New("lazy write failed 2")
		w2.release <- err2
		if err := awaitStateResult(t, syncDone); !errors.Is(err, err2) {
			t.Fatalf("Sync err = %v, want %v", err, err2)
		}

		go func() { syncDone <- store.Sync() }()
		w3 := awaitStateWrite(t, writes)
		w3.release <- nil
		if err := awaitStateResult(t, syncDone); err != nil {
			t.Fatalf("recovery Sync err = %v", err)
		}

		reopened, err := NewJSONStateStore(filepath.Dir(store.path))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		if ok, err := reopened.LoadBackendState("cube.pods", &got); err != nil || !ok || got["k"] != "v" {
			t.Fatalf("reopened cube.pods = (ok=%v, err=%v, got=%v)", ok, err, got)
		}
	})

	t.Run("mixed_batch_rollback_and_retry", func(t *testing.T) {
		store := newStateStoreTestStore(t)
		if err := store.SaveBackendState("agentenv.pods", []string{"orig"}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveBackendState("e2b.images", []string{"img-a", "img-b"}); err != nil {
			t.Fatal(err)
		}
		writes := blockStateWrites(t, store)

		holdDone := make(chan error, 1)
		go func() { holdDone <- store.SaveRoute(RouteRecord{Kind: "pod", ID: "hold"}) }()
		wHold := awaitStateWrite(t, writes)

		podRouteDone := make(chan error, 1)
		imgDone := make(chan error, 1)
		go func() {
			podRouteDone <- store.SaveBackendStateWithPodRoutes("agentenv.pods", []string{"p1"}, EngineTypeAgentENV, []string{"p1"})
		}()
		go func() {
			imgDone <- deleteStringForTest(store, "e2b.images", "img-a")
		}()
		awaitStateMutation(t, store, func(s persistedState) bool {
			hasP1 := false
			for _, r := range s.Routes {
				if r.ID == "p1" {
					hasP1 = true
				}
			}
			return hasP1 && len(e2bSection[[]string](t, s, "images")) == 1
		})

		wHold.release <- nil
		wMixed := awaitStateWrite(t, writes)
		if err := awaitStateResult(t, holdDone); err != nil {
			t.Fatal(err)
		}
		diskErr := errors.New("mixed batch failed")
		wMixed.release <- diskErr
		if err := awaitStateResult(t, podRouteDone); !errors.Is(err, diskErr) {
			t.Fatalf("podRouteDone err = %v, want %v", err, diskErr)
		}
		if err := awaitStateResult(t, imgDone); !errors.Is(err, diskErr) {
			t.Fatalf("imgDone err = %v, want %v", err, diskErr)
		}

		// No-op retry must flush the rolled-back agentenv.pods/routes AND the retained e2b.images deletion.
		retryDone := make(chan error, 1)
		go func() { retryDone <- deleteStringForTest(store, "e2b.images", "img-a") }()
		wRetry := awaitStateWrite(t, writes)
		wRetry.release <- nil
		if err := awaitStateResult(t, retryDone); err != nil {
			t.Fatalf("retry err = %v", err)
		}

		reopened, err := NewJSONStateStore(filepath.Dir(store.path))
		if err != nil {
			t.Fatal(err)
		}
		var pods []string
		if ok, err := reopened.LoadBackendState("agentenv.pods", &pods); err != nil || !ok || len(pods) != 1 || pods[0] != "orig" {
			t.Fatalf("reopened agentenv.pods = (ok=%v, err=%v, pods=%v), want [orig]", ok, err, pods)
		}
		routes, err := reopened.LoadRoutes()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range routes {
			if r.ID == "p1" {
				t.Fatalf("rolled-back route p1 was persisted: %+v", routes)
			}
		}
		var images []string
		if ok, err := reopened.LoadBackendState("e2b.images", &images); err != nil || !ok || len(images) != 1 || images[0] != "img-b" {
			t.Fatalf("reopened e2b.images = (ok=%v, err=%v, images=%v), want [img-b]", ok, err, images)
		}
	})
}

func TestStateStoreUpdateBackendStateNoOpDoesNotBreakConcurrentRollback(t *testing.T) {
	store := newStateStoreTestStore(t)
	if err := store.SaveBackendState("agentenv.pods", []string{"orig"}); err != nil {
		t.Fatal(err)
	}
	writes := blockStateWrites(t, store)

	podRouteDone := make(chan error, 1)
	go func() {
		podRouteDone <- store.SaveBackendStateWithPodRoutes("agentenv.pods", []string{"p1"}, EngineTypeAgentENV, []string{"p1"})
	}()
	w1 := awaitStateWrite(t, writes)

	// Concurrent no-op UpdateBackendState on the same path must not replace json.RawMessage
	// with *[]string while w1 is inflight, or w1's rollback cannot match writtenRaw.
	entered := make(chan struct{})
	noopDone := make(chan error, 1)
	go func() {
		noopDone <- UpdateBackendState(store, "agentenv.pods", func(pods *[]string) (bool, error) {
			close(entered)
			return false, nil
		})
	}()
	awaitUpdateEnteredWait(t, store, entered)

	diskErr := errors.New("pod route write failed")
	w1.release <- diskErr
	if err := awaitStateResult(t, podRouteDone); !errors.Is(err, diskErr) {
		t.Fatalf("podRouteDone err = %v, want %v", err, diskErr)
	}
	if err := awaitStateResult(t, noopDone); !errors.Is(err, diskErr) {
		t.Fatalf("noopDone err = %v, want %v", err, diskErr)
	}

	var pods []string
	if ok, err := store.LoadBackendState("agentenv.pods", &pods); err != nil || !ok || len(pods) != 1 || pods[0] != "orig" {
		t.Fatalf("in-memory agentenv.pods after rollback = (ok=%v, err=%v, pods=%v), want [orig]", ok, err, pods)
	}
	routes, err := store.LoadRoutes()
	if err != nil || len(routes) != 0 {
		t.Fatalf("in-memory routes after rollback = (err=%v, routes=%+v), want empty", err, routes)
	}

	// Ensure a subsequent flush persists the rolled-back state cleanly.
	syncDone := make(chan error, 1)
	go func() { syncDone <- store.Sync() }()
	w2 := awaitStateWrite(t, writes)
	w2.release <- nil
	if err := awaitStateResult(t, syncDone); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewJSONStateStore(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := reopened.LoadBackendState("agentenv.pods", &pods); err != nil || !ok || len(pods) != 1 || pods[0] != "orig" {
		t.Fatalf("reopened agentenv.pods = (ok=%v, err=%v, pods=%v), want [orig]", ok, err, pods)
	}
	routes, err = reopened.LoadRoutes()
	if err != nil || len(routes) != 0 {
		t.Fatalf("reopened routes = (err=%v, routes=%+v), want empty", err, routes)
	}
}
