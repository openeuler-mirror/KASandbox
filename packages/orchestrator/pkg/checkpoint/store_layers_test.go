//go:build linux

package checkpoint

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// makeStoreAndBase builds an empty store and a template base header sized for
// nLayers single-block layers.
func makeStoreAndBase(t *testing.T, nLayers int) (*Store, *header.Header, int64) {
	t.Helper()

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	blockSize := int64(4096)
	meta := header.NewTemplateMetadata(uuid.New(), uint64(blockSize), uint64(blockSize*int64(nLayers+8)))
	base, err := header.NewHeader(meta, nil)
	if err != nil {
		t.Fatalf("NewHeader: %v", err)
	}

	return store, base, blockSize
}

// appendCheckpoint runs the create path against the store directly: Prepare,
// AppendLayer with one fresh sealed layer, Commit. The temp snapshot and
// dirty-bitmap files stand in for the artifacts Firecracker would write.
func appendCheckpoint(t *testing.T, store *Store, base *header.Header, layersDir, sandboxID string, i int) (*Entry, string) {
	t.Helper()

	parent, broken := store.BaseState(sandboxID)
	if broken {
		t.Fatalf("checkpoint %d: chain broken", i)
	}

	entry, err := store.Prepare(sandboxID, fmt.Sprintf("c%d", i), parent)
	if err != nil {
		t.Fatalf("Prepare(%d): %v", i, err)
	}

	layerID := uuid.New()
	sealedPath := filepath.Join(layersDir, "layer-"+layerID.String())
	layer := &rootfs.SealedLayer{
		Path:         sealedPath,
		Size:         int64(base.Metadata.Size),
		BlockSize:    int64(base.Metadata.BlockSize),
		DirtyOffsets: []int64{int64(i) * int64(base.Metadata.BlockSize)},
	}

	view, err := store.AppendLayer(sandboxID, base, layerID, layer, entry.RootfsHeaderPath())
	if err != nil {
		t.Fatalf("AppendLayer(%d): %v", i, err)
	}
	if view.LayerID != layerID.String() {
		t.Fatalf("AppendLayer(%d): view.LayerID = %q, want %q", i, view.LayerID, layerID)
	}

	writeTempArtifacts(t, entry)

	if err := store.Commit(entry, MemModeIncremental, view); err != nil {
		t.Fatalf("Commit(%d): %v", i, err)
	}

	return entry, layerID.String()
}

func writeTempArtifacts(t *testing.T, entry *Entry) {
	t.Helper()

	for _, p := range []string{entry.TempMemDiff(), entry.TempSnapfile(), entry.TempMemBitmap()} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("write temp artifact %s: %v", p, err)
		}
	}
}

func TestLayerStackRebuildsFromChain(t *testing.T) {
	const n = 40

	store, base, _ := makeStoreAndBase(t, n)
	sandboxID := "sbx-chain"
	layersDir, err := store.LayersDir(sandboxID)
	if err != nil {
		t.Fatalf("LayersDir: %v", err)
	}

	ids := make([]string, n)
	for i := 0; i < n; i++ {
		_, id := appendCheckpoint(t, store, base, layersDir, sandboxID, i)
		ids[i] = id
	}

	// 1) The restore-side disk view stacks every layer, bottom to top: one
	// per checkpoint on the chain, oldest first.
	entries := store.List(sandboxID)
	if len(entries) != n {
		t.Fatalf("List: %d entries, want %d", len(entries), n)
	}
	target, ok := store.Get(sandboxID, entries[n-1].ID)
	if !ok {
		t.Fatalf("Get last: not found")
	}

	view, err := store.DiskViewForEntry(target)
	if err != nil {
		t.Fatalf("DiskViewForEntry: %v", err)
	}
	if len(view) != n {
		t.Fatalf("DiskViewForEntry: %d layers, want %d", len(view), n)
	}
	for i := 0; i < n; i++ {
		want := filepath.Join(layersDir, "layer-"+ids[i])
		if view[i].Path != want {
			t.Fatalf("DiskViewForEntry[%d].Path = %q, want %q", i, view[i].Path, want)
		}
		if len(view[i].DirtyOffsets) != 1 || view[i].DirtyOffsets[0] != int64(i)*int64(base.Metadata.BlockSize) {
			t.Fatalf("DiskViewForEntry[%d] offsets = %v", i, view[i].DirtyOffsets)
		}
	}

	// 2) The index is append-only: exactly one line per commit, and the line
	// size does not grow with the chain (an O(1) per-commit cost).
	data, err := os.ReadFile(filepath.Join(store.Root(), sandboxID, indexFileName))
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != n {
		t.Fatalf("index has %d lines, want %d", len(lines), n)
	}
	minLen, maxLen := len(lines[0]), len(lines[0])
	for _, l := range lines {
		if len(l) < minLen {
			minLen = len(l)
		}
		if len(l) > maxLen {
			maxLen = len(l)
		}
		if !json.Valid([]byte(l)) {
			t.Fatalf("index line is not valid JSON: %q", l)
		}
	}
	if maxLen-minLen > 400 {
		t.Fatalf("index line size grows with the chain: min %d B, max %d B", minLen, maxLen)
	}

	// 3) Each entry's own serialized size is O(1) — the cumulative layer list
	// is gone.
	first, ok := store.Get(sandboxID, entries[0].ID)
	if !ok {
		t.Fatalf("Get first: not found")
	}
	firstJSON, _ := json.Marshal(first)
	lastJSON, _ := json.Marshal(target)
	if delta := len(lastJSON) - len(firstJSON); delta > 300 {
		t.Fatalf("entry JSON grew with the chain: first %d B, last %d B", len(firstJSON), len(lastJSON))
	}
}

func TestDeletedCheckpointKeepsLayerForDescendants(t *testing.T) {
	const n = 6

	store, base, _ := makeStoreAndBase(t, n)
	sandboxID := "sbx-delete"
	layersDir, err := store.LayersDir(sandboxID)
	if err != nil {
		t.Fatalf("LayersDir: %v", err)
	}

	ids := make([]string, n)
	for i := 0; i < n; i++ {
		_, id := appendCheckpoint(t, store, base, layersDir, sandboxID, i)
		ids[i] = id
	}

	// Delete a middle checkpoint: it has children, so it is hidden, not
	// physically removed.
	entries := store.List(sandboxID)
	if len(entries) != n {
		t.Fatalf("List: %d entries, want %d", len(entries), n)
	}
	deleted := entries[2].ID
	if err := store.Delete(sandboxID, deleted); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Descendants still stack the deleted checkpoint's layer.
	last := entries[n-1]
	view, err := store.DiskViewForEntry(last)
	if err != nil {
		t.Fatalf("DiskViewForEntry: %v", err)
	}
	if len(view) != n {
		t.Fatalf("DiskViewForEntry: %d layers, want %d", len(view), n)
	}
	want := filepath.Join(layersDir, "layer-"+ids[2])
	if view[2].Path != want {
		t.Fatalf("layer of deleted checkpoint = %q, want %q", view[2].Path, want)
	}

	// Index carries the hide event.
	data, _ := os.ReadFile(filepath.Join(store.Root(), sandboxID, indexFileName))
	if !strings.Contains(string(data), `"hide":"`+deleted) {
		t.Fatalf("index has no hide line for %s:\n%s", deleted, data)
	}
}

func TestRescuedEpochKeepsLayerForSuccessor(t *testing.T) {
	store, base, _ := makeStoreAndBase(t, 4)
	sandboxID := "sbx-rescue"
	layersDir, err := store.LayersDir(sandboxID)
	if err != nil {
		t.Fatalf("LayersDir: %v", err)
	}

	// A healthy root checkpoint.
	entry0, id0 := appendCheckpoint(t, store, base, layersDir, sandboxID, 0)

	// The next create is rescued as hidden after its layer was appended
	// (simulating a commit-phase failure).
	entry1, err := store.Prepare(sandboxID, "rescued", entry0.ID)
	if err != nil {
		t.Fatalf("Prepare(1): %v", err)
	}
	layerID1 := uuid.New()
	sealed1 := filepath.Join(layersDir, "layer-"+layerID1.String())
	view1, err := store.AppendLayer(sandboxID, base, layerID1, &rootfs.SealedLayer{
		Path:         sealed1,
		Size:         int64(base.Metadata.Size),
		BlockSize:    int64(base.Metadata.BlockSize),
		DirtyOffsets: []int64{int64(1) * int64(base.Metadata.BlockSize)},
	}, entry1.RootfsHeaderPath())
	if err != nil {
		t.Fatalf("AppendLayer(rescued): %v", err)
	}
	writeTempArtifacts(t, entry1)
	if err := store.CommitHidden(entry1, MemModeIncremental, view1); err != nil {
		t.Fatalf("CommitHidden: %v", err)
	}
	// The next checkpoint's parent is the rescued epoch.
	if parent, broken := store.BaseState(sandboxID); broken || parent != entry1.ID {
		t.Fatalf("base = %q broken=%v, want %q", parent, broken, entry1.ID)
	}

	entry2, err := store.Prepare(sandboxID, "successor", entry1.ID)
	if err != nil {
		t.Fatalf("Prepare(2): %v", err)
	}
	layerID2 := uuid.New()
	sealed2 := filepath.Join(layersDir, "layer-"+layerID2.String())
	view2, err := store.AppendLayer(sandboxID, base, layerID2, &rootfs.SealedLayer{
		Path:         sealed2,
		Size:         int64(base.Metadata.Size),
		BlockSize:    int64(base.Metadata.BlockSize),
		DirtyOffsets: []int64{int64(2) * int64(base.Metadata.BlockSize)},
	}, entry2.RootfsHeaderPath())
	if err != nil {
		t.Fatalf("AppendLayer(2): %v", err)
	}
	writeTempArtifacts(t, entry2)
	if err := store.Commit(entry2, MemModeIncremental, view2); err != nil {
		t.Fatalf("Commit(2): %v", err)
	}

	// The successor's stack includes the rescued epoch's layer.
	view, err := store.DiskViewForEntry(entry2)
	if err != nil {
		t.Fatalf("DiskViewForEntry: %v", err)
	}
	if len(view) != 3 {
		t.Fatalf("DiskViewForEntry: %d layers, want 3", len(view))
	}
	want := filepath.Join(layersDir, "layer-"+layerID1.String())
	if view[1].Path != want {
		t.Fatalf("rescued layer = %q, want %q", view[1].Path, want)
	}

	// The root checkpoint's layer sits at the bottom of the stack.
	root := filepath.Join(layersDir, "layer-"+id0)
	if view[0].Path != root {
		t.Fatalf("root layer = %q, want %q", view[0].Path, root)
	}
}

// TestFullRootCheckpointKeepsOlderLayers is the regression test for rebuilding
// a checkpoint's disk stack from the in-memory tree. A checkpoint that roots a
// fresh subtree — a full capture taken without dirty tracking, or a broken
// chain healing with one — has ParentID "" while the sandbox's disk stack
// keeps growing. Rebuilding from the ancestor chain would return only its own
// layer and a restore would silently serve stale blocks for everything below.
func TestFullRootCheckpointKeepsOlderLayers(t *testing.T) {
	const n = 3

	store, base, _ := makeStoreAndBase(t, n+1)
	sandboxID := "sbx-full-root"
	layersDir, err := store.LayersDir(sandboxID)
	if err != nil {
		t.Fatalf("LayersDir: %v", err)
	}

	ids := make([]string, 0, n+1)
	for i := 0; i < n; i++ {
		_, id := appendCheckpoint(t, store, base, layersDir, sandboxID, i)
		ids = append(ids, id)
	}

	// A full capture roots a new subtree: ParentID "" but the disk stack still
	// holds every earlier layer and the new layer stacks on top.
	full, err := store.Prepare(sandboxID, "full-root", "")
	if err != nil {
		t.Fatalf("Prepare(full): %v", err)
	}
	fullID := uuid.New()
	fullPath := filepath.Join(layersDir, "layer-"+fullID.String())
	view, err := store.AppendLayer(sandboxID, base, fullID, &rootfs.SealedLayer{
		Path:         fullPath,
		Size:         int64(base.Metadata.Size),
		BlockSize:    int64(base.Metadata.BlockSize),
		DirtyOffsets: []int64{int64(n) * int64(base.Metadata.BlockSize)},
	}, full.RootfsHeaderPath())
	if err != nil {
		t.Fatalf("AppendLayer(full): %v", err)
	}
	writeTempArtifacts(t, full)
	if err := store.Commit(full, MemModeFull, view); err != nil {
		t.Fatalf("Commit(full): %v", err)
	}
	ids = append(ids, fullID.String())

	if full.ParentID != "" {
		t.Fatalf("full checkpoint ParentID = %q, want root", full.ParentID)
	}

	got, err := store.DiskViewForEntry(full)
	if err != nil {
		t.Fatalf("DiskViewForEntry(full): %v", err)
	}
	if len(got) != n+1 {
		t.Fatalf("DiskViewForEntry(full): %d layers, want %d", len(got), n+1)
	}
	for i := range ids {
		want := filepath.Join(layersDir, "layer-"+ids[i])
		if got[i].Path != want {
			t.Fatalf("DiskViewForEntry(full)[%d].Path = %q, want %q", i, got[i].Path, want)
		}
	}
}

// TestDiskViewRejectsEntryWithoutLayer covers the upgrade path: a manifest
// written before per-entry layer recording has no Rootfs.LayerID, so its disk
// stack cannot be rebuilt. That must fail loudly instead of returning an empty
// view a restore would treat as "no layers on top of the template".
func TestDiskViewRejectsEntryWithoutLayer(t *testing.T) {
	store, _, _ := makeStoreAndBase(t, 1)

	legacy := &Entry{
		ID:        "ckpt_legacy",
		SandboxID: "sbx-legacy",
		Rootfs:    &RootfsView{HeaderPath: "/nonexistent/rootfs.header"},
	}

	if _, err := store.DiskViewForEntry(legacy); err == nil {
		t.Fatalf("DiskViewForEntry accepted an entry with no recorded layer")
	}
}

// TestDiskViewRejectsIncompleteStack covers a disk-parent link lost to pruning
// (an entry hidden for long enough to be removed while a new-root descendant
// still needs its layer). The walk cannot tell that hole from the template
// base; the header cross-check must turn it into an error instead of a partial
// restore that silently drops the missing layer's blocks.
func TestDiskViewRejectsIncompleteStack(t *testing.T) {
	const n = 3

	store, base, _ := makeStoreAndBase(t, n)
	sandboxID := "sbx-hole"
	layersDir, err := store.LayersDir(sandboxID)
	if err != nil {
		t.Fatalf("LayersDir: %v", err)
	}

	for i := 0; i < n; i++ {
		appendCheckpoint(t, store, base, layersDir, sandboxID, i)
	}

	entries := store.List(sandboxID)
	if len(entries) != n {
		t.Fatalf("List: %d entries, want %d", len(entries), n)
	}
	last, ok := store.Get(sandboxID, entries[n-1].ID)
	if !ok {
		t.Fatalf("Get last: not found")
	}

	// Simulate the middle entry having been pruned out of the in-memory tree;
	// its layer file and the last checkpoint's header still reference it.
	store.mu.Lock()
	delete(store.bySandbox[sandboxID], entries[1].ID)
	store.mu.Unlock()

	if _, err := store.DiskViewForEntry(last); err == nil {
		t.Fatalf("DiskViewForEntry accepted an incomplete disk stack")
	}
}
