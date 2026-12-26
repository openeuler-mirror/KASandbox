package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func newAgentPodStateStore(t *testing.T, dir string) *JSONStateStore {
	t.Helper()
	store, err := NewJSONStateStoreWithPersistence(dir, false)
	if err != nil {
		t.Fatalf("NewJSONStateStoreWithPersistence: %v", err)
	}
	return store
}

func TestAgentPodStateStoreDoesNotReadOrWriteStateFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent-state-dir")
	store := newAgentPodStateStore(t, dir)
	if err := store.SaveRoute(RouteRecord{Kind: "pod", ID: "pod-1", Engine: EngineTypeE2B}); err != nil {
		t.Fatalf("SaveRoute: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("state dir should still be created at startup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("memory-only store wrote state file: stat err = %v", err)
	}
}

func TestAgentPodStateStoreIgnoresExistingFileAndKeepsMemoryState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "state.json")
	preexisting := []byte(`{"version":1,"routes":[{"kind":"pod","id":"persisted","engine":"e2b"}]}`)
	if err := os.WriteFile(statePath, preexisting, 0o600); err != nil {
		t.Fatal(err)
	}

	store := newAgentPodStateStore(t, dir)
	routes, err := store.LoadRoutes()
	if err != nil {
		t.Fatalf("LoadRoutes: %v", err)
	}
	if len(routes) != 0 {
		t.Fatalf("memory-only store read pre-existing file: %+v", routes)
	}

	if err := store.SaveRoute(RouteRecord{Kind: "pod", ID: "pod-1", Engine: EngineTypeE2B}); err != nil {
		t.Fatalf("SaveRoute: %v", err)
	}
	if err := store.SaveBackendStateWithPodRoutes("e2b.pods", []map[string]string{{"sandbox_id": "sb1"}}, EngineTypeE2B, []string{"pod-2"}); err != nil {
		t.Fatalf("SaveBackendStateWithPodRoutes: %v", err)
	}
	if err := store.SaveCleanupTask(CleanupTask{ID: "task-1", Runtime: EngineTypeE2B, SandboxID: "pod-1", ResourceType: "sandbox"}); err != nil {
		t.Fatalf("SaveCleanupTask: %v", err)
	}

	routes, err = store.LoadRoutes()
	if err != nil {
		t.Fatalf("LoadRoutes after save: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("routes = %+v, want 2 in-memory records", routes)
	}
	var pods []map[string]string
	found, err := store.LoadBackendState("e2b.pods", &pods)
	if err != nil || !found || len(pods) != 1 || pods[0]["sandbox_id"] != "sb1" {
		t.Fatalf("LoadBackendState = (%v, %v), pods=%+v", found, err, pods)
	}
	tasks, err := store.LoadCleanupTasks()
	if err != nil || len(tasks) != 1 || tasks[0].ID != "task-1" {
		t.Fatalf("LoadCleanupTasks = %v, %v", tasks, err)
	}
	if err := store.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if !bytes.Equal(data, preexisting) {
		t.Fatalf("memory-only store modified state file: %s", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("unexpected files after memory-only saves: %v", entries)
	}
}

func TestDefaultStateStoreStillPersists(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store, err := NewJSONStateStore(dir)
	if err != nil {
		t.Fatalf("NewJSONStateStore: %v", err)
	}
	if err := store.SaveRoute(RouteRecord{Kind: "pod", ID: "pod-1", Engine: EngineTypeE2B}); err != nil {
		t.Fatalf("SaveRoute: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("default store did not persist state.json: %v", err)
	}
}
