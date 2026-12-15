// Package checkpoint implements the host side of sandbox checkpoint/rollback:
// a per-sandbox tree of diff checkpoints and the service that answers the
// in-sandbox checkpoint port (49984) on the host.
//
// Each checkpoint stores only the pages its epoch dirtied (a sparse diff
// file plus a bitmap sidecar); the tree roots at the sandbox's start memory
// source. A restore never re-materializes a full image on disk — the revert
// set is resolved page-by-page through the target's ancestor chain. This is
// what makes checkpoints O(dirty pages) on any filesystem: nothing here
// depends on reflink.
//
// Restoring rolls the live Firecracker process back in place; there is no
// rebuild route. Rolling back does not prune: checkpoints newer than the
// target stay restorable as branches (the next checkpoint's parent is the
// restore target), and deletion is an explicit API that hides entries still
// referenced by descendants instead of breaking their chains.
//
// Checkpoints are host-local and live only as long as the sandbox does: the
// files sit under the store root, and an orchestrator restart takes every
// sandbox with it anyway. The on-disk index exists so a run can be inspected
// after the fact, not to survive a restart.
package checkpoint

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
)

const (
	// indexFileName is a sandbox's append-only event log (JSONL): one line
	// per publish/hide/remove. It is a debugging and inspection aid, never
	// state the store depends on. It used to be a single JSON document named
	// index.json, so an environment upgraded in place may still have a legacy
	// index.json next to the new .jsonl file — replay tools must handle both.
	indexFileName     = "index.jsonl"
	manifestFileName  = "manifest.json"
	snapfileFileName  = "snapfile"
	memDiffFileName   = "mem_diff"
	memBitmapFileName = "mem_bitmap"
	rootfsHeaderName  = "rootfs.header"

	// Materialized rollback inputs, written next to the target checkpoint
	// for the duration of one restore.
	revertMemFileName    = "revert_mem"
	revertBitmapFileName = "revert_bitmap"

	// layersDirName holds sealed rootfs write layers. They are sandbox-private
	// bookkeeping, not checkpoint artifacts: several checkpoints' views can
	// reference the same layer, so deleting a checkpoint never deletes layers.
	// They are reclaimed with the sandbox.
	layersDirName = "layers"

	tempSuffix = ".tmp"
)

// State of a checkpoint. Only committed checkpoints are visible to Get/List;
// a half-written snapshot must never be restorable.
const (
	StatePrepared  = "prepared"
	StateCommitted = "committed"
)

// MemMode records what the memory file holds.
const (
	// MemModeFull: Firecracker wrote the complete guest memory. A full
	// checkpoint is a self-sufficient tree root: content resolution
	// terminates at it and never consults anything older. Taken when the
	// incremental chain is unavailable (dirty tracking off) or broken (an
	// epoch was lost).
	MemModeFull = "full"
	// MemModeIncremental: the file holds only the pages dirtied since the
	// parent checkpoint (or since the sandbox started, for a first
	// checkpoint), each at its guest-physical offset, holes elsewhere. Same
	// name as on the reflink branch, where the increment is written into a
	// clone of the parent instead of into a sparse file.
	MemModeIncremental = "incremental"
)

// RootfsLayer is one sealed write layer referenced by a checkpoint's rootfs
// view. The path points into the sandbox's shared layers directory.
type RootfsLayer struct {
	BuildID string `json:"build_id"`
	Path    string `json:"path"`
}

// RootfsView describes the disk state at checkpoint time: the serialized
// merged header (template base plus every sealed layer up to this point) and
// the one sealed layer this checkpoint appended. Each entry records only its
// own layer id and the layer it stacked on; the full stack for a restore is
// rebuilt by walking those recorded disk parents (see layerStackLocked).
// Keeping the view O(1) is what makes the checkpoint index O(n) instead of
// O(n²) — every entry used to carry the whole cumulative layer list.
type RootfsView struct {
	HeaderPath string `json:"header_path"`
	LayerID    string `json:"layer_id,omitempty"`
	// LayerParentID is the disk parent of the layer this checkpoint
	// appended: the top of the live layer stack just before the append (the
	// template base build id for the first layer). The restore-side disk
	// view is rebuilt by walking these disk parents — not the in-memory
	// checkpoint tree — so a checkpoint that roots a fresh subtree (full
	// capture without dirty tracking, or a broken chain healing with a full
	// capture) still stacks every layer the sandbox's disk actually
	// accumulated, instead of silently dropping the layers older than the
	// new root.
	LayerParentID string `json:"layer_parent_id,omitempty"`
}

// Entry is one checkpoint of one sandbox — one node of the sandbox's
// checkpoint tree. ParentID names the checkpoint its diff is relative to;
// "" means the tree root, the sandbox's start memory source. The tree shape
// follows use: checkpoints chain linearly until a restore, after which the
// next checkpoint's parent is the restore target and the newer checkpoints
// remain as a branch.
type Entry struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`
	SandboxID string    `json:"sandbox_id"`
	CreatedAt time.Time `json:"created_at"`
	State     string    `json:"state"`

	// ParentID is the checkpoint this entry's diff is relative to; "" for a
	// root (diff against the start memory source, or a full capture).
	ParentID string `json:"parent_id,omitempty"`

	// Hidden marks an entry that is part of the tree but not of the API:
	// deleted while descendants still resolve pages through it, or the
	// rescued epoch of a failed create. List never shows it and Get never
	// returns it; content resolution and revert unions use it like any
	// other committed entry.
	Hidden bool `json:"hidden,omitempty"`

	Dir      string `json:"dir"`
	Snapfile string `json:"snapfile"`
	MemDiff  string `json:"mem_diff"`
	MemMode  string `json:"mem_mode,omitempty"`

	// MemBitmap is the sidecar recording which pages this checkpoint's
	// snapshot wrote — one epoch's dirty set. It is both the revert-set
	// ingredient and the page index of MemDiff; a diff checkpoint without
	// one is unusable. Full checkpoints may omit it (implicitly all ones).
	MemBitmap string `json:"mem_bitmap,omitempty"`

	Rootfs *RootfsView `json:"rootfs,omitempty"`
}

// TempSnapfile is where the snapshot is written before commit.
func (e *Entry) TempSnapfile() string { return e.Snapfile + tempSuffix }

// TempMemDiff is where the memory diff is written before commit.
func (e *Entry) TempMemDiff() string { return e.MemDiff + tempSuffix }

// TempMemBitmap is where the dirty bitmap sidecar is written before commit.
func (e *Entry) TempMemBitmap() string { return e.MemBitmap + tempSuffix }

// RootfsHeaderPath is where the merged rootfs header of this checkpoint goes.
func (e *Entry) RootfsHeaderPath() string { return filepath.Join(e.Dir, rootfsHeaderName) }

// baseRef records what the next checkpoint's diff is relative to — its
// parent-to-be in the tree. Absent from the map: the sandbox has no
// checkpoints yet, so the next diff is relative to the start memory source
// (the root). invalid: an epoch was lost and the chain is broken — the next
// checkpoint must capture full memory and become a new self-sufficient root,
// and until it does the sandbox cannot roll back.
type baseRef struct {
	entryID string
	invalid bool
}

// Store holds the checkpoints of every sandbox on this node, plus per-sandbox
// bookkeeping that is not part of any checkpoint: the parent-to-be of the
// next checkpoint and the per-sandbox operation lock.
type Store struct {
	root string

	mu        sync.Mutex
	bySandbox map[string]map[string]*Entry
	bases     map[string]baseRef
	rootfs    map[string]*rootfsState
	opLocks   map[string]*sync.Mutex
}

func NewStore(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create checkpoint store root: %w", err)
	}

	return &Store{
		root:      root,
		bySandbox: make(map[string]map[string]*Entry),
		bases:     make(map[string]baseRef),
		rootfs:    make(map[string]*rootfsState),
		opLocks:   make(map[string]*sync.Mutex),
	}, nil
}

// Root is where the store keeps every sandbox's checkpoints.
func (s *Store) Root() string {
	return s.root
}

// LockSandbox serializes checkpoint operations on one sandbox. Create,
// restore and delete each hold this for their full duration: the memory base
// and the rootfs layer stack are per-sandbox state that two operations must
// not advance concurrently.
func (s *Store) LockSandbox(sandboxID string) func() {
	s.mu.Lock()
	l, ok := s.opLocks[sandboxID]
	if !ok {
		l = &sync.Mutex{}
		s.opLocks[sandboxID] = l
	}
	s.mu.Unlock()

	l.Lock()

	return l.Unlock
}

// LayersDir returns (and creates) the sandbox's sealed-layer directory.
func (s *Store) LayersDir(sandboxID string) (string, error) {
	if err := validateID(sandboxID); err != nil {
		return "", fmt.Errorf("invalid sandbox id: %w", err)
	}

	dir := filepath.Join(s.root, sandboxID, layersDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("failed to create layers dir: %w", err)
	}

	return dir, nil
}

// BaseState reports the parent of the next checkpoint: the entry id ("" for
// the start-source root) and whether the chain is broken, in which case the
// next checkpoint must capture full memory and restores are refused until
// it does.
func (s *Store) BaseState(sandboxID string) (parentID string, broken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b := s.bases[sandboxID]

	return b.entryID, b.invalid
}

// Prepare reserves an entry, creates its directory and journals it as
// prepared, so the caller can write the snapshot into the temp files. The
// entry is not visible to Get or List until Commit. parentID is the
// checkpoint the diff is taken against — "" for a root capture.
func (s *Store) Prepare(sandboxID string, name string, parentID string) (*Entry, error) {
	if err := validateID(sandboxID); err != nil {
		return nil, fmt.Errorf("invalid sandbox id: %w", err)
	}

	id := fmt.Sprintf("ckpt_%d", time.Now().UnixNano())
	dir := filepath.Join(s.root, sandboxID, id)

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create checkpoint dir: %w", err)
	}

	e := &Entry{
		ID:        id,
		Name:      name,
		SandboxID: sandboxID,
		CreatedAt: time.Now().UTC(),
		State:     StatePrepared,
		ParentID:  parentID,
		Dir:       dir,
		Snapfile:  filepath.Join(dir, snapfileFileName),
		MemDiff:   filepath.Join(dir, memDiffFileName),
		MemBitmap: filepath.Join(dir, memBitmapFileName),
	}

	if err := writeManifest(e); err != nil {
		os.RemoveAll(dir)

		return nil, err
	}

	return e, nil
}

// commitFiles moves the temp artifacts into their final names, durably. A
// diff checkpoint must have its sidecar: it is the only record of which
// pages the diff file holds, so without it neither content resolution nor
// revert sets can ever use the entry.
func commitFiles(e *Entry, memMode string, withSnapfile bool) error {
	files := [][2]string{
		{e.TempMemDiff(), e.MemDiff},
	}
	if withSnapfile {
		files = append(files, [2]string{e.TempSnapfile(), e.Snapfile})
	} else {
		// A hidden entry is never a restore target: only its diff and
		// sidecar take part in resolution and revert unions.
		os.Remove(e.TempSnapfile())
		e.Snapfile = ""
	}
	if _, err := os.Stat(e.TempMemBitmap()); err == nil {
		files = append(files, [2]string{e.TempMemBitmap(), e.MemBitmap})
	} else if memMode == MemModeIncremental {
		return fmt.Errorf("firecracker wrote no dirty bitmap sidecar; diff checkpoints need one")
	} else {
		e.MemBitmap = ""
	}

	for _, f := range files {
		if err := syncFile(f[0]); err != nil {
			return fmt.Errorf("failed to sync %s: %w", f[0], err)
		}

		if err := os.Rename(f[0], f[1]); err != nil {
			return fmt.Errorf("failed to move %s into place: %w", f[0], err)
		}
	}

	if err := syncDir(e.Dir); err != nil {
		return fmt.Errorf("failed to sync checkpoint dir: %w", err)
	}

	return nil
}

// Commit publishes a prepared entry: temp files are fsynced and renamed into
// place, the manifest flips to committed, and the next checkpoint's parent
// becomes this entry. The caller must have finished writing the temp files,
// including having resumed the VM.
func (s *Store) Commit(e *Entry, memMode string, rootfs *RootfsView) error {
	e.MemMode = memMode
	e.Rootfs = rootfs

	if err := commitFiles(e, memMode, true); err != nil {
		return err
	}

	e.State = StateCommitted
	if err := writeManifest(e); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.publishLocked(e)
}

// CommitHidden publishes a failed checkpoint's artifacts as a hidden entry.
// Once Firecracker has written the snapshot the epoch has advanced: the diff
// file holds the only copy of that epoch's pages and the sidecar is the only
// record of which pages those are. As a hidden committed entry the epoch
// stays a sound part of the tree — content resolution and revert unions use
// it like any other — while the API never shows it. The create RPC still
// fails; only the epoch survives.
func (s *Store) CommitHidden(e *Entry, memMode string, rootfs *RootfsView) error {
	e.MemMode = memMode
	e.Hidden = true
	// Keep the layer this create appended: a rescued epoch can be the base of
	// a later checkpoint, and layerStackLocked rebuilds that checkpoint's
	// stack by walking the recorded disk parents.
	e.Rootfs = rootfs

	if err := commitFiles(e, memMode, false); err != nil {
		return err
	}

	os.Remove(e.RootfsHeaderPath())

	e.State = StateCommitted
	if err := writeManifest(e); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.publishLocked(e)
}

// publishLocked records a committed entry and makes it the base: Firecracker
// cleared its dirty bitmap when it wrote the snapshot, so from now on the
// live set counts from this moment and the next increment is relative to it.
func (s *Store) publishLocked(e *Entry) error {
	entries, ok := s.bySandbox[e.SandboxID]
	if !ok {
		entries = make(map[string]*Entry)
		s.bySandbox[e.SandboxID] = entries
	}
	entries[e.ID] = e

	s.setBaseLocked(e.SandboxID, baseRef{entryID: e.ID})

	return s.appendIndex(e.SandboxID, indexLine{Entry: e})
}

// InvalidateBase marks the sandbox's incremental chain broken: the epoch
// advanced (Firecracker cleared its dirty bitmap) but the file it produced
// could not be kept, so no future diff can account for that epoch's pages.
// The next checkpoint must capture full memory and become a new root, and
// until it does restores are refused — an incomplete revert would be a
// silently corrupted guest, which is strictly worse than an error.
func (s *Store) InvalidateBase(sandboxID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.setBaseLocked(sandboxID, baseRef{invalid: true})
}

// SetBaseToEntry makes a committed checkpoint the next checkpoint's parent.
// Called after a restore: dirty tracking restarted from zero at rollback, so
// the next diff is relative to exactly this entry — which is how a branch
// grows from the restore target instead of the abandoned tip.
func (s *Store) SetBaseToEntry(e *Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.setBaseLocked(e.SandboxID, baseRef{entryID: e.ID})
}

// setBaseLocked moves the base. A hidden entry that stops being the base was
// kept only for that role plus whatever hangs off it, so it is pruned once
// nothing resolves through it any more.
func (s *Store) setBaseLocked(sandboxID string, b baseRef) {
	prev := s.bases[sandboxID]
	s.bases[sandboxID] = b

	if prev.entryID == "" || prev.entryID == b.entryID {
		return
	}

	prevEntry, ok := s.bySandbox[sandboxID][prev.entryID]
	if !ok || !prevEntry.Hidden {
		return
	}

	s.pruneLocked(sandboxID, prevEntry)
}

// pruneLocked removes e if it is hidden, has no children and is not the
// base — no ancestor chain and no revert path runs through it any more —
// and then its parent on the same terms, up the tree.
func (s *Store) pruneLocked(sandboxID string, e *Entry) {
	entries := s.bySandbox[sandboxID]
	base := s.bases[sandboxID]

	for cur := e; cur != nil && cur.Hidden && cur.ID != base.entryID && !hasChildLocked(entries, cur.ID); {
		parentID := cur.ParentID

		delete(entries, cur.ID)
		os.RemoveAll(cur.Dir)

		cur = entries[parentID]
	}
}

// ancestorChainLocked returns target and its ancestors, newest first,
// ending at a root (ParentID ""). Every link must exist: the deletion rules
// hide referenced entries instead of removing them, so a missing parent is
// corruption, not a normal state.
func ancestorChainLocked(entries map[string]*Entry, target *Entry) ([]*Entry, error) {
	var chain []*Entry
	for e := target; ; {
		chain = append(chain, e)
		if e.ParentID == "" {
			break
		}

		p, ok := entries[e.ParentID]
		if !ok {
			return nil, fmt.Errorf("checkpoint %s references missing parent %s", e.ID, e.ParentID)
		}
		e = p
	}

	return chain, nil
}

// layerStackLocked returns the sealed layers a checkpoint's disk view stacks,
// bottom to top. It rebuilds the stack by walking the recorded *disk* parents —
// each entry records the layer it appended and the layer that layer stacked
// on — not the in-memory checkpoint tree. The two agree only while every
// checkpoint is a diff against its tree parent. A checkpoint that roots a
// fresh subtree (a full capture without dirty tracking, or a broken chain
// healing with a full capture) still stacks the layers the sandbox's disk
// actually accumulated; walking the ancestor chain instead would silently drop
// every layer older than the new root and serve stale blocks on restore.
//
// The walk ends at the template base build: the first layer records a disk
// parent that no checkpoint appended. A link lost to pruning looks the same to
// the walk as that base, so the caller cross-checks the result against the
// checkpoint's own header (see DiskViewForEntry).
func (s *Store) layerStackLocked(e *Entry) ([]RootfsLayer, error) {
	byLayer := make(map[string]*Entry, len(s.bySandbox[e.SandboxID]))
	for _, cur := range s.bySandbox[e.SandboxID] {
		if cur.Rootfs != nil && cur.Rootfs.LayerID != "" {
			byLayer[cur.Rootfs.LayerID] = cur
		}
	}

	var topDown []RootfsLayer
	for cur := e; ; {
		if cur.Rootfs == nil || cur.Rootfs.LayerID == "" {
			return nil, fmt.Errorf("checkpoint %s has no recorded layer to rebuild the disk view from", cur.ID)
		}

		topDown = append(topDown, RootfsLayer{
			BuildID: cur.Rootfs.LayerID,
			Path:    filepath.Join(s.root, e.SandboxID, layersDirName, "layer-"+cur.Rootfs.LayerID),
		})

		parent := cur.Rootfs.LayerParentID
		if parent == "" {
			return nil, fmt.Errorf("checkpoint %s records no disk parent for layer %s", cur.ID, cur.Rootfs.LayerID)
		}

		next, ok := byLayer[parent]
		if !ok {
			// No checkpoint appended this build: it is the template base.
			break
		}
		cur = next
	}

	layers := make([]RootfsLayer, len(topDown))
	for i, l := range topDown {
		layers[len(topDown)-1-i] = l
	}

	return layers, nil
}

// revertPathLocked returns the checkpoints whose epoch bitmaps cover every
// page that may differ between the current base moment and the target
// moment: both tree branches walked down to (and excluding) their lowest
// common ancestor. A page in neither branch was written on neither side of
// the fork, so both moments inherited it unchanged from the common ancestor
// and it needs no revert. targetChain is target's ancestor chain; baseID ""
// (no checkpoint yet) makes the whole target chain the path.
func revertPathLocked(entries map[string]*Entry, baseID string, targetChain []*Entry) ([]*Entry, error) {
	inTargetChain := map[string]bool{"": true}
	for _, e := range targetChain {
		inTargetChain[e.ID] = true
	}

	var path []*Entry

	lca := baseID
	for !inTargetChain[lca] {
		e, ok := entries[lca]
		if !ok {
			return nil, fmt.Errorf("current base %s is missing from the store", lca)
		}

		path = append(path, e)
		lca = e.ParentID
	}

	for _, e := range targetChain {
		if e.ID == lca {
			break
		}

		path = append(path, e)
	}

	return path, nil
}

// StartMemSource is the sandbox's start memory device — the root of the
// checkpoint tree. It mirrors the relevant part of block.ReadonlyDevice
// without this package importing the sandbox packages. ReadAt only accepts
// BlockSize()-aligned ranges (the template memfile is served by a chunker
// with that contract), so the materializer reads aligned windows and slices.
type StartMemSource interface {
	ReadAt(ctx context.Context, b []byte, off int64) (int, error)
	BlockSize() int64
}

// entryBitmap loads a checkpoint's epoch bitmap: its sidecar, or the
// implicit all-ones bitmap of a full capture written without one. A diff
// checkpoint without a sidecar is unusable — nothing records which pages
// its file holds — and poisons any restore whose path or resolution
// reaches it.
// entryContentBitmap says which pages a checkpoint's memory file can serve
// when resolving content for a restore. For a diff capture that is its epoch
// sidecar; a full capture holds every page whatever its sidecar records, so
// it terminates resolution and nothing below it is ever read.
func entryContentBitmap(e *Entry, pageSize uint64, numPages uint64) (*dirtyBitmap, error) {
	if e.MemMode == MemModeFull {
		return allOnesBitmap(pageSize, numPages), nil
	}

	return entryBitmap(e, pageSize, numPages)
}

func entryBitmap(e *Entry, pageSize uint64, numPages uint64) (*dirtyBitmap, error) {
	if e.MemBitmap == "" {
		if e.MemMode == MemModeFull {
			return allOnesBitmap(pageSize, numPages), nil
		}

		return nil, fmt.Errorf("checkpoint %s has no dirty bitmap sidecar", e.ID)
	}

	bm, err := readDirtyBitmap(e.MemBitmap)
	if err != nil {
		return nil, fmt.Errorf("failed to read sidecar of checkpoint %s: %w", e.ID, err)
	}
	if bm.pageSize != pageSize || bm.numPages != numPages {
		return nil, fmt.Errorf(
			"sidecar of checkpoint %s describes %d pages of %d bytes, guest has %d pages of %d",
			e.ID, bm.numPages, bm.pageSize, numPages, pageSize,
		)
	}

	return bm, nil
}

// MaterializeRevert builds the two files an in-place rollback to target
// needs: the revert bitmap — every page that may differ between the
// sandbox's memory now and the target moment, i.e. the union of the epoch
// bitmaps on the tree path from the current base to the target plus the
// live dirty set Firecracker just exported — and a sparse memory file
// holding the target-moment content of exactly those pages, each at its
// guest-physical offset. Firecracker then writes back precisely these pages
// and re-derives the same union itself, so nothing it touches can fall into
// a file hole.
//
// Content is resolved per page through the target's ancestor chain: the
// newest checkpoint at or before the target whose bitmap holds the page
// provides it from its memory file. A full capture roots the chain and holds
// every page, so resolution stops there; baseDev, the sandbox's start memory
// source, is only reached by trees rooted on a diff (CHECKPOINT_FULL_ROOT
// off, or checkpoints taken before it existed).
//
// The returned cleanup removes both files and is safe to call no matter how
// the rollback went.
func (s *Store) MaterializeRevert(ctx context.Context, sandboxID string, targetID string, liveBitmapPath string, baseDev StartMemSource, timings sandbox.PhaseTimings) (memPath string, bitmapPath string, cleanup func(), err error) {
	var st matStats

	planStart := time.Now()
	plan, err := s.planRevert(sandboxID, targetID, liveBitmapPath)
	st.plan = time.Since(planStart)
	if err != nil {
		return "", "", nil, err
	}

	revert, target := plan.revert, plan.target

	memPath = filepath.Join(target.Dir, revertMemFileName+tempSuffix)
	bitmapPath = filepath.Join(target.Dir, revertBitmapFileName+tempSuffix)
	cleanup = func() {
		os.Remove(memPath)
		os.Remove(bitmapPath)
	}

	copyStart := time.Now()
	if err := writeRevertMemFile(ctx, memPath, revert, plan.chain, plan.chainBitmaps, baseDev, &st); err != nil {
		cleanup()

		return "", "", nil, err
	}
	st.report(timings, time.Since(copyStart))

	if err := revert.writeTo(bitmapPath); err != nil {
		cleanup()

		return "", "", nil, fmt.Errorf("failed to write revert bitmap: %w", err)
	}

	return memPath, bitmapPath, cleanup, nil
}

// MaterializeRevertDirect resolves the same revert set MaterializeRevert
// does, but writes the target-moment content straight into the live
// Firecracker process's guest memory instead of staging a file for
// Firecracker to read back. The caller sends the rollback request without a
// memory file and Firecracker skips the memory write-back.
//
// Nothing is written to disk, so the returned cleanup is a no-op and the
// paths are empty. A failure once a write into guest memory has been
// attempted comes back as RevertDirectTornError: the paused VM then holds
// a mix of the current and the target moment and must never be resumed.
// Failures before that — the plan, the chain's diff files, the buffers —
// leave the VM untouched and come back plain, for the caller to resume.
func (s *Store) MaterializeRevertDirect(ctx context.Context, sandboxID string, targetID string, liveBitmapPath string, baseDev StartMemSource, fcProc *fc.Process, timings sandbox.PhaseTimings) (memPath string, bitmapPath string, cleanup func(), err error) {
	var st matStats

	// Failures up to this point leave the VM untouched and the rollback
	// resumable; failures past it do not.
	mapStart := time.Now()
	writer, err := fcProc.NewGuestMemWriter(ctx)
	st.mappings = time.Since(mapStart)
	if err != nil {
		return "", "", nil, err
	}

	planStart := time.Now()
	plan, err := s.planRevert(sandboxID, targetID, liveBitmapPath)
	st.plan = time.Since(planStart)
	if err != nil {
		return "", "", nil, err
	}

	copyStart := time.Now()
	err = writeRevertMem(ctx, writer, plan.revert, plan.chain, plan.chainBitmaps, baseDev, &st)
	st.report(timings, time.Since(copyStart))
	if err != nil {
		// Torn only once guest memory was actually touched. The writer
		// marks itself touched on entry to its first write — a syscall
		// that failed mid-flight may still have landed bytes — so a
		// failure before any write attempt (a missing diff file, a
		// failed buffer) stays what it is: a resumable error with the
		// VM still at its current state.
		if writer.Touched() {
			return "", "", nil, sandbox.RevertDirectTornError{Err: fmt.Errorf("failed to write revert set into guest memory: %w", err)}
		}

		return "", "", nil, err
	}

	return "", "", func() {}, nil
}

// revertPlan is a rollback's resolved page set together with the sources
// its content comes from: the target's ancestor chain (newest at or before
// the target first) and per-entry bitmaps of the pages each chain member
// holds content for.
type revertPlan struct {
	target       *Entry
	revert       *dirtyBitmap
	chain        []*Entry
	chainBitmaps []*dirtyBitmap
}

// matStats is where the time inside the materialize half of a rollback
// went. It splits what used to be one opaque "materialize" number — the
// mapping query, the revert-set plan, and the copy broken into its scan,
// read and write halves — so the timings breakdown can name the next
// target instead of guessing at it. Counts are syscalls, bytes are split
// by source: diff files of the chain versus the start memory source.
type matStats struct {
	mappings time.Duration
	plan     time.Duration

	read  time.Duration
	write time.Duration

	readCalls  uint64
	writeCalls uint64
	diffBytes  uint64
	baseBytes  uint64
}

// report folds the stats into the phase timings as mat_* keys, with scan
// derived as the copy total minus its read and write halves. Parallel
// workers overlap their reads and writes, so those halves are aggregate
// busy time and can exceed the wall — the derived scan is clamped, and the
// copy total measured around the whole call is the wall to trust.
// copyTotal is the caller's measurement around the whole writeRevertMem
// call.
func (st *matStats) report(t sandbox.PhaseTimings, copyTotal time.Duration) {
	if t == nil || st == nil {
		return
	}

	scan := copyTotal - st.read - st.write
	if scan < 0 {
		scan = 0
	}

	t.SetUs("mat_mappings", uint64(st.mappings.Microseconds()))
	t.SetUs("mat_plan", uint64(st.plan.Microseconds()))
	t.SetUs("mat_copy", uint64(copyTotal.Microseconds()))
	t.SetUs("mat_read", uint64(st.read.Microseconds()))
	t.SetUs("mat_write", uint64(st.write.Microseconds()))
	t.SetUs("mat_scan", uint64(scan.Microseconds()))

	t["mat_reads"] = float64(st.readCalls)
	t["mat_writes"] = float64(st.writeCalls)
	t.SetMB("mat_diff_mb", float64(st.diffBytes)/(1024*1024))
	t.SetMB("mat_base_mb", float64(st.baseBytes)/(1024*1024))
}

// planRevert resolves a rollback's page set: the live dirty set exported at
// pause time unioned with the pages dirtied in every epoch since the target
// checkpoint. Both halves are needed: the live set covers what the VM dirtied
// since its last save, and the epoch bitmaps cover what moved between the
// target and that save.
func (s *Store) planRevert(sandboxID string, targetID string, liveBitmapPath string) (*revertPlan, error) {
	s.mu.Lock()

	entries := s.bySandbox[sandboxID]
	target, ok := entries[targetID]
	if !ok || target.State != StateCommitted {
		s.mu.Unlock()

		return nil, fmt.Errorf("checkpoint %s not found", targetID)
	}

	base := s.bases[sandboxID]
	if base.invalid {
		s.mu.Unlock()

		return nil, fmt.Errorf("the incremental chain is broken (an epoch was lost); take a new checkpoint before restoring")
	}

	chain, err := ancestorChainLocked(entries, target)
	if err != nil {
		s.mu.Unlock()

		return nil, err
	}

	pathEntries, err := revertPathLocked(entries, base.entryID, chain)
	if err != nil {
		s.mu.Unlock()

		return nil, err
	}
	s.mu.Unlock()

	live, err := readDirtyBitmap(liveBitmapPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read live dirty bitmap: %w", err)
	}

	revert := live.clone()
	for _, e := range pathEntries {
		epoch, err := entryBitmap(e, revert.pageSize, revert.numPages)
		if err != nil {
			return nil, err
		}

		if err := revert.merge(epoch); err != nil {
			return nil, err
		}
	}

	chainBitmaps := make([]*dirtyBitmap, len(chain))
	for i, e := range chain {
		bm, err := entryContentBitmap(e, revert.pageSize, revert.numPages)
		if err != nil {
			return nil, err
		}

		chainBitmaps[i] = bm
	}

	return &revertPlan{
		target:       target,
		revert:       revert,
		chain:        chain,
		chainBitmaps: chainBitmaps,
	}, nil
}

// readAlignedFromBase fills b from the start memory source, whose ReadAt
// contract is block-aligned offsets and lengths: the covering aligned window
// is read block by block into a scratch buffer and the requested span copied
// out. memSize clamps the window — the device ends with guest memory.
func readAlignedFromBase(ctx context.Context, dev StartMemSource, b []byte, off int64, memSize int64) (int, error) {
	bs := dev.BlockSize()
	if bs <= 0 || (off%bs == 0 && int64(len(b))%bs == 0) {
		return dev.ReadAt(ctx, b, off)
	}

	lo := off / bs * bs
	hi := (off + int64(len(b)) + bs - 1) / bs * bs
	if hi > memSize {
		hi = memSize
	}

	scratch := make([]byte, hi-lo)
	for blockOff := lo; blockOff < hi; blockOff += bs {
		blockLen := min(bs, hi-blockOff)
		if _, err := dev.ReadAt(ctx, scratch[blockOff-lo:blockOff-lo+blockLen], blockOff); err != nil {
			return 0, err
		}
	}

	return copy(b, scratch[off-lo:]), nil
}

// revertSink receives the target-moment content of the revert set at the
// flat memory-file offsets the dirty bitmaps are indexed in.
type revertSink interface {
	WriteAt(b []byte, off int64) error
}

// fileSink writes revert content into the sparse memory file Firecracker
// reads back during the rollback.
type fileSink struct{ f *os.File }

func (s *fileSink) WriteAt(b []byte, off int64) error {
	if _, err := s.f.WriteAt(b, off); err != nil {
		return fmt.Errorf("failed to write revert content at offset %d: %w", off, err)
	}

	return nil
}

// writeRevertMemFile writes the revert set into a sparse file at path,
// sized to the full guest memory (the rollback endpoint validates the
// length).
func writeRevertMemFile(ctx context.Context, path string, revert *dirtyBitmap, chain []*Entry, chainBitmaps []*dirtyBitmap, baseDev StartMemSource, st *matStats) (e error) {
	out, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("failed to create revert memory file: %w", err)
	}
	defer func() {
		if closeErr := out.Close(); e == nil && closeErr != nil {
			e = fmt.Errorf("failed to close revert memory file: %w", closeErr)
		}
	}()

	pageSize := revert.pageSize
	if err := out.Truncate(int64(revert.numPages * pageSize)); err != nil {
		return fmt.Errorf("failed to size revert memory file: %w", err)
	}

	return writeRevertMem(ctx, &fileSink{f: out}, revert, chain, chainBitmaps, baseDev, st)
}

// writeRevertMem writes the target-moment content of every page set in
// revert through the sink: the set is scanned into copy units a word at a
// time, the sources those units read are opened once, and the copy itself
// runs on one goroutine — or spread over revertWorkers when the set is
// large. Workers always join before it returns: a caller deciding whether
// guest memory was torn must know that nothing is still in flight.
func writeRevertMem(ctx context.Context, sink revertSink, revert *dirtyBitmap, chain []*Entry, chainBitmaps []*dirtyBitmap, baseDev StartMemSource, st *matStats) error {
	units := scanCopyPlan(revert, chainBitmaps)

	srcs, err := openCopySources(units, chain, baseDev)
	if err != nil {
		return err
	}
	defer srcs.Close()

	c := revertCopier{
		srcs:     srcs,
		sink:     sink,
		pageSize: revert.pageSize,
		memSize:  int64(revert.numPages * revert.pageSize),
	}

	totalPages := 0
	for _, u := range units {
		totalPages += int(u.pages)
	}

	if len(units) > 1 && uint64(totalPages)*revert.pageSize >= revertParallelBytes {
		return c.moveParallel(ctx, units, st)
	}

	c.buf = make([]byte, int(revertExtentPages)*int(revert.pageSize))

	return c.moveUnits(ctx, units, st)
}

// revertExtentPages caps how many pages one copy unit holds: units are the
// granularity of batching and of parallelism, and a worker's buffer is one
// unit's worst case.
const revertExtentPages = 1024

// revertBatchPieces caps how many units one batched write carries. A real
// revert set's scattered half — page tables, daemon pages, slab — arrives
// as thousands of single pages; a vectorized sink moves a batch in one
// syscall where a page-at-a-time writer would pay two.
const revertBatchPieces = 64

// revertWorkers is how many goroutines a large revert set spreads over.
// The copy is memory-bandwidth work and the units have no ordering among
// them, so parallel workers translate almost directly into wall time.
const revertWorkers = 4

// revertParallelBytes is the copy size above which workers pay for their
// own buffers; below it one goroutine moves the whole plan.
const revertParallelBytes = 8 << 20

// copyUnit is one piece of the copy plan: a run of consecutive revert
// pages, resolved from one source, small enough for one read and one
// write. src is a chain index, or -1 for the start memory source.
type copyUnit struct {
	startPage uint64
	pages     uint64
	src       int
}

// scanCopyPlan resolves the revert set into copy units, walking the bitmap
// a word at a time — a clear word skips sixty-four pages at a stride, which
// matters when the set is a few thousand scattered pages in half a million.
// Runs break where the set does or the source changes; long runs split at
// revertExtentPages so one unit stays one read and one write.
func scanCopyPlan(revert *dirtyBitmap, chainBitmaps []*dirtyBitmap) []copyUnit {
	resolve := func(page uint64) int {
		for i, bm := range chainBitmaps {
			if bm.contains(page) {
				return i
			}
		}

		return -1
	}

	var units []copyUnit

	runStart, runPages, runSrc := uint64(0), uint64(0), 0
	inRun := false

	closeRun := func() {
		units = append(units, copyUnit{startPage: runStart, pages: runPages, src: runSrc})
		inRun = false
	}

	for w, word := range revert.words {
		if word == 0 {
			if inRun {
				closeRun()
			}

			continue
		}

		base := uint64(w) * 64
		limit := min(uint64(64), revert.numPages-base)
		for i := uint64(0); i < limit; i++ {
			if word&(1<<i) == 0 {
				if inRun {
					closeRun()
				}

				continue
			}

			page := base + i
			src := resolve(page)
			switch {
			case !inRun:
				runStart, runPages, runSrc, inRun = page, 1, src, true
			case src != runSrc || runPages >= revertExtentPages:
				closeRun()
				runStart, runPages, runSrc, inRun = page, 1, src, true
			default:
				runPages++
			}
		}
	}

	if inRun {
		closeRun()
	}

	return units
}

// copySources is the read side of a copy plan: the chain's diff files,
// opened once for the sources the plan actually reads, plus the start
// memory source. os.File.ReadAt is pread and the start source is
// lock-guarded on its side, so any number of workers can share one.
type copySources struct {
	diffFiles map[int]*os.File
	baseDev   StartMemSource
}

func openCopySources(units []copyUnit, chain []*Entry, baseDev StartMemSource) (*copySources, error) {
	srcs := map[int]bool{}
	for _, u := range units {
		if u.src >= 0 {
			srcs[u.src] = true
		}
	}

	cs := &copySources{diffFiles: make(map[int]*os.File, len(srcs)), baseDev: baseDev}
	for src := range srcs {
		f, err := os.Open(chain[src].MemDiff)
		if err != nil {
			for _, opened := range cs.diffFiles {
				opened.Close()
			}

			return nil, fmt.Errorf("failed to open diff of checkpoint %s: %w", chain[src].ID, err)
		}

		cs.diffFiles[src] = f
	}

	return cs, nil
}

func (cs *copySources) Close() {
	for _, f := range cs.diffFiles {
		f.Close()
	}
}

// revertCopier moves copy units into a sink. One instance belongs to one
// goroutine: the buffer and the batch slices are not shared. The sources
// and the sink are, and both are safe for that (positional pread, pwrite,
// process_vm_writev).
type revertCopier struct {
	srcs     *copySources
	sink     revertSink
	buf      []byte
	pageSize uint64
	memSize  int64
}

// vecSink is a sink that can move many scattered pieces in one syscall.
type vecSink interface {
	WriteVec(pieces [][]byte, offs []int64) error
}

// moveUnits reads each unit's pages from its source and writes them,
// batching the writes: pieces accumulate in the buffer until the batch is
// full or the buffer is, then go out together — one WriteVec for sinks
// that vectorize, one WriteAt per piece otherwise.
func (c *revertCopier) moveUnits(ctx context.Context, units []copyUnit, st *matStats) error {
	pieces := make([][]byte, 0, revertBatchPieces)
	offs := make([]int64, 0, revertBatchPieces)

	flush := func() error {
		if len(pieces) == 0 {
			return nil
		}

		writeStart := time.Now()

		var err error
		if vs, ok := c.sink.(vecSink); ok {
			err = vs.WriteVec(pieces, offs)
			if st != nil {
				st.writeCalls++
			}
		} else {
			for i := range pieces {
				if st != nil {
					st.writeCalls++
				}
				if err = c.sink.WriteAt(pieces[i], offs[i]); err != nil {
					break
				}
			}
		}

		if st != nil {
			st.write += time.Since(writeStart)
		}

		pieces = pieces[:0]
		offs = offs[:0]

		return err
	}

	pos := 0
	for _, u := range units {
		n := int(u.pages) * int(c.pageSize)
		off := int64(u.startPage * c.pageSize)

		if pos+n > len(c.buf) {
			if err := flush(); err != nil {
				return err
			}

			pos = 0
		}

		b := c.buf[pos : pos+n]
		pos += n

		// A diff file's data at these offsets is present by construction
		// (the page is in its bitmap). A short read can only mean the file
		// ends early; the bytes past it are zeros, and the buffer is
		// reused, so the tail must be cleared explicitly.
		readStart := time.Now()

		var (
			nread int
			err   error
		)
		if u.src < 0 {
			nread, err = readAlignedFromBase(ctx, c.srcs.baseDev, b, off, c.memSize)
		} else {
			nread, err = c.srcs.diffFiles[u.src].ReadAt(b, off)
		}

		if st != nil {
			st.read += time.Since(readStart)
			st.readCalls++
			if u.src < 0 {
				st.baseBytes += uint64(n)
			} else {
				st.diffBytes += uint64(n)
			}
		}

		if err != nil && err != io.EOF {
			return fmt.Errorf("failed to read revert content at offset %d: %w", off, err)
		}
		clear(b[nread:])

		pieces = append(pieces, b)
		offs = append(offs, off)

		if len(pieces) == revertBatchPieces {
			if err := flush(); err != nil {
				return err
			}

			pos = 0
		}
	}

	return flush()
}

// moveParallel spreads the units over revertWorkers goroutines, split by
// pages so equal unit counts are not mistaken for equal work, and
// contiguously so units reading adjacent file offsets stay together. Every
// worker joins before the first error is returned: with writes possibly in
// flight, "failed" must still mean "finished failing".
func (c *revertCopier) moveParallel(ctx context.Context, units []copyUnit, st *matStats) error {
	total := 0
	for _, u := range units {
		total += int(u.pages)
	}

	workers := min(revertWorkers, len(units))

	var slices [][]copyUnit
	i, acc := 0, 0
	for w := 1; w <= workers; w++ {
		bound := total * w / workers
		start := i

		for i < len(units) && (acc < bound || w == workers) {
			acc += int(units[i].pages)
			i++
		}

		slices = append(slices, units[start:i])
	}

	errs := make([]error, len(slices))
	stats := make([]matStats, len(slices))

	var wg sync.WaitGroup
	for w := range slices {
		if len(slices[w]) == 0 {
			continue
		}

		wg.Add(1)
		go func(w int) {
			defer wg.Done()

			// Per-worker copy of the copier: everything shared is
			// concurrency-safe, everything private gets its own.
			cp := *c
			cp.buf = make([]byte, int(revertExtentPages)*int(c.pageSize))

			errs[w] = cp.moveUnits(ctx, slices[w], &stats[w])
		}(w)
	}
	wg.Wait()

	// Parallel reads and writes overlap, so their summed durations say
	// aggregate busy time, not wall time; the copy total measured around
	// this call is the wall.
	for w := range stats {
		if st != nil {
			st.read += stats[w].read
			st.write += stats[w].write
			st.readCalls += stats[w].readCalls
			st.writeCalls += stats[w].writeCalls
			st.diffBytes += stats[w].diffBytes
			st.baseBytes += stats[w].baseBytes
		}
	}

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// Discard removes a prepared entry's directory. It is for cleaning up after a
// failed snapshot; any epoch rescue (CommitHidden) must happen before this.
func (s *Store) Discard(e *Entry) {
	if e == nil || e.Dir == "" || e.State != StatePrepared {
		return
	}

	os.RemoveAll(e.Dir)
}

// Get returns a committed, visible checkpoint. Hidden entries are tree
// bookkeeping, not API objects: they cannot be restored to or deleted.
func (s *Store) Get(sandboxID string, id string) (*Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.bySandbox[sandboxID][id]
	if !ok || e.Hidden {
		return nil, false
	}

	return e, ok
}

// List returns a sandbox's visible checkpoints, oldest first.
func (s *Store) List(sandboxID string) []*Entry {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries := make([]*Entry, 0, len(s.bySandbox[sandboxID]))
	for _, e := range s.bySandbox[sandboxID] {
		if e.Hidden {
			continue
		}

		entries = append(entries, e)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].CreatedAt.Before(entries[j].CreatedAt)
	})

	return entries
}

// hasChildLocked reports whether any entry's diff is relative to id.
func hasChildLocked(entries map[string]*Entry, id string) bool {
	for _, e := range entries {
		if e.ParentID == id {
			return true
		}
	}

	return false
}

// Delete removes a checkpoint from the API. An entry that descendants still
// resolve pages through — one with children, or the parent-to-be of the
// next checkpoint — is hidden instead of removed: deleting its files would
// silently break every chain through it (the gsd implementation does exactly
// that). A leaf is removed physically, and hidden ancestors that just lost
// their last child are reclaimed with it.
func (s *Store) Delete(sandboxID string, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, ok := s.bySandbox[sandboxID]
	if !ok {
		return fmt.Errorf("sandbox %s has no checkpoints", sandboxID)
	}

	e, ok := entries[id]
	if !ok || e.Hidden {
		return fmt.Errorf("checkpoint %s not found", id)
	}

	base := s.bases[sandboxID]

	if hasChildLocked(entries, id) || base.entryID == id {
		// Hidden entries are never restore targets, so the snapfile and the
		// rootfs header file go; the diff and its sidecar stay, because
		// descendants resolve pages through them. The rootfs view stays too:
		// the layer this entry appended is part of every descendant's disk
		// stack, and layerStackLocked rebuilds those stacks by walking the
		// recorded disk parents.
		e.Hidden = true
		os.Remove(e.Snapfile)
		os.Remove(e.RootfsHeaderPath())
		e.Snapfile = ""

		if err := writeManifest(e); err != nil {
			return err
		}

		return s.appendIndex(sandboxID, indexLine{Hide: id})
	}

	parentID := e.ParentID
	delete(entries, id)
	if err := os.RemoveAll(e.Dir); err != nil {
		return fmt.Errorf("failed to remove checkpoint dir: %w", err)
	}

	s.pruneLocked(sandboxID, entries[parentID])

	return s.appendIndex(sandboxID, indexLine{Remove: id})
}

// RemoveSandbox drops every checkpoint, layer and base of a sandbox, for when
// it goes away.
func (s *Store) RemoveSandbox(sandboxID string) error {
	if err := validateID(sandboxID); err != nil {
		return fmt.Errorf("invalid sandbox id: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.bySandbox, sandboxID)
	delete(s.bases, sandboxID)
	delete(s.rootfs, sandboxID)
	delete(s.opLocks, sandboxID)

	if err := os.RemoveAll(filepath.Join(s.root, sandboxID)); err != nil {
		return fmt.Errorf("failed to remove sandbox checkpoints: %w", err)
	}

	return nil
}

func writeManifest(e *Entry) error {
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	path := filepath.Join(e.Dir, manifestFileName)
	tmp := path + tempSuffix
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("failed to write manifest: %w", err)
	}

	if err := syncFile(tmp); err != nil {
		return fmt.Errorf("failed to sync manifest: %w", err)
	}

	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("failed to replace manifest: %w", err)
	}

	return syncDir(e.Dir)
}

// indexLine is one line of a sandbox's append-only index file (JSONL). A
// publish appends the committed entry; a delete that only hides an entry
// appends hide; a delete that removes files appends remove. Nothing reads
// the file at runtime — repairs and inspection replay the lines in order,
// the last line for an entry id winning — so it is a debugging aid, not
// state the store depends on.
type indexLine struct {
	Entry  *Entry `json:"entry,omitempty"`
	Hide   string `json:"hide,omitempty"`
	Remove string `json:"remove,omitempty"`
}

// appendIndex appends one event line to the sandbox's index. Unlike the
// full-tree rewrite this used to be, its cost does not grow with the number
// of checkpoints already taken: one commit appends one entry, whether the
// sandbox holds ten checkpoints or a thousand. Not fsynced — the entry's own
// manifest and the durable snapshot files are what a rebuild would trust,
// and the runtime state lives in memory, not here.
func (s *Store) appendIndex(sandboxID string, line indexLine) error {
	data, err := json.Marshal(line)
	if err != nil {
		return fmt.Errorf("failed to marshal checkpoint index line: %w", err)
	}

	data = append(data, '\n')

	path := filepath.Join(s.root, sandboxID, indexFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("failed to open checkpoint index: %w", err)
	}

	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("failed to append checkpoint index line: %w", err)
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close checkpoint index: %w", err)
	}

	return nil
}

func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	return f.Sync()
}

func syncDir(path string) error {
	return syncFile(path)
}

// validateID rejects anything that would let an id escape the store root.
func validateID(id string) error {
	if id == "" {
		return fmt.Errorf("empty id")
	}

	if strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return fmt.Errorf("id %q contains path separators", id)
	}

	return nil
}
