package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
)

// CheckpointToFiles pauses the VM, has Firecracker write a snapshot of it to
// snapfilePath and memfilePath, and resumes it.
//
// This is not Pause: nothing is exported into a template and the sandbox keeps
// running afterwards. The files are Firecracker's own snapshot output, so they
// can be handed straight back to it later.
//
// With diff set, the memory file only holds the pages dirtied since the
// previous snapshot, written at their original offsets. The caller passes a
// file that already holds the previous full view, so the overwrite yields the
// full view of this moment. Dirty page tracking has to have been armed when
// the VM was started or loaded.
//
// epochAdvanced reports whether Firecracker wrote the snapshot: doing so
// clears its dirty-page bitmap, so from that point on the memory file is the
// only valid base for the next Diff and must be preserved even if a later
// step fails.
func (s *Sandbox) CheckpointToFiles(ctx context.Context, snapfilePath string, memfilePath string, dirtyBitmapPath string, diff bool, sealedLayerPath string, timings PhaseTimings) (epochAdvanced bool, layer *rootfs.SealedLayer, e error) {
	ctx, span := tracer.Start(ctx, "sandbox-checkpoint-to-files")
	defer span.End()

	if err := s.waitForRootfsSeal(ctx); err != nil {
		return false, nil, err
	}
	if err := s.waitForMemorySeal(ctx); err != nil {
		return false, nil, err
	}

	provider := s.Rootfs()

	sealer, ok := provider.(rootfs.LayerSealer)
	if !ok {
		return false, nil, fmt.Errorf("rootfs provider %T cannot seal write layers", provider)
	}

	process := s.process
	fcProcess, fcOk := process.(*fc.Process)
	if !fcOk {
		return false, nil, errors.New("in-place checkpoint requires the firecracker backend")
	}

	// How long the sandbox is frozen is the cost that matters here — not how
	// long the whole operation takes — so it is measured on its own.
	pausedAt := time.Now()

	if s.androidServices != nil {
		if err := s.androidServices.Stop(ctx); err != nil {
			return false, nil, fmt.Errorf("failed to stop Android host services before snapshot: %w", err)
		}
	}

	if err := timings.Timed("pause", func() error { return process.Pause(ctx) }); err != nil {
		return false, nil, fmt.Errorf("failed to pause VM: %w", err)
	}

	// Resume even if the snapshot fails, and even if the caller gave up on us
	// meanwhile — a paused VM everyone believes is running is worse than a
	// missing snapshot.
	defer func() {
		if err := timings.Timed("resume", func() error { return process.ResumeVM(context.WithoutCancel(ctx)) }); err != nil {
			e = errors.Join(e, fmt.Errorf("failed to resume VM after snapshot: %w", err))
		}

		timings.Mark("frozen", pausedAt)
		checkpointPausedHistogram.Record(ctx, time.Since(pausedAt).Milliseconds())
	}()

	logger.L().Info(ctx, "creating VM snapshot",
		logger.WithSandboxID(s.Runtime.SandboxID),
		zap.Bool("diff", diff),
		zap.String("snapfile_path", snapfilePath),
		zap.String("memfile_path", memfilePath),
	)
	snapshotStart := time.Now()
	if err := timings.Timed("snapshot", func() error {
		return fcProcess.CreateSnapshotWithMemFile(ctx, snapfilePath, memfilePath, dirtyBitmapPath, diff)
	}); err != nil {
		logger.L().Error(ctx, "failed to create VM snapshot",
			logger.WithSandboxID(s.Runtime.SandboxID),
			zap.Bool("diff", diff),
			zap.Duration("duration", time.Since(snapshotStart)),
			zap.Error(err),
		)
		return false, nil, fmt.Errorf("failed to create snapshot: %w", err)
	}
	logger.L().Info(ctx, "VM snapshot created",
		logger.WithSandboxID(s.Runtime.SandboxID),
		zap.Bool("diff", diff),
		zap.Duration("duration", time.Since(snapshotStart)),
	)

	// The disk is sealed inside the same pause window, so the layer and the
	// memory file are images of the same instant — anything the guest had not
	// flushed to disk yet is in the memory image, exactly as it was.
	newCachePath := filepath.Join(
		filepath.Dir(s.files.SandboxCacheRootfsPath(s.config.StorageConfig)),
		fmt.Sprintf("rootfs-%s-%s.cow", s.Runtime.SandboxID, uuid.NewString()),
	)

	sealStart := time.Now()
	layer, err := sealer.SealLayer(ctx, newCachePath, sealedLayerPath)
	timings.Mark("seal", sealStart)
	if err != nil {
		// The snapshot exists, so the epoch has advanced regardless.
		return true, nil, fmt.Errorf("failed to seal rootfs write layer: %w", err)
	}

	return true, layer, nil
}

// RootfsHeader returns the header describing the sandbox's template rootfs —
// the base of its layer stack.
func (s *Sandbox) RootfsHeader() (*header.Header, error) {
	device, err := s.Template.Rootfs()
	if err != nil {
		return nil, fmt.Errorf("failed to get template rootfs: %w", err)
	}

	return device.Header(), nil
}

// assembleView builds the read path of a checkpoint's disk view: the template
// base with the checkpoint's sealed layers stacked on top, each reopened from
// its raw layer file with the block knowledge from its sidecar.
func (s *Sandbox) assembleView(ctx context.Context, layers []RestoreLayer) (block.ReadonlyDevice, error) {
	base, err := s.Template.Rootfs()
	if err != nil {
		return nil, fmt.Errorf("failed to get template rootfs: %w", err)
	}

	size, err := base.Size(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get rootfs size: %w", err)
	}
	blockSize := base.BlockSize()

	var device block.ReadonlyDevice = base
	for _, layer := range layers {
		cache, err := block.NewCache(size, blockSize, layer.Path, false)
		if err != nil {
			return nil, fmt.Errorf("failed to reopen sealed layer %s: %w", layer.Path, err)
		}

		cache.MarkCached(layer.DirtyOffsets)
		device = block.NewSealedView(device, cache)
	}

	return device, nil
}

// newCowPath returns a fresh, unique path for a write layer file.
func (s *Sandbox) newCowPath() string {
	return filepath.Join(
		filepath.Dir(s.files.SandboxCacheRootfsPath(s.config.StorageConfig)),
		fmt.Sprintf("rootfs-%s-%s.cow", s.Runtime.SandboxID, uuid.NewString()),
	)
}

// RevertMaterializer builds what an in-place rollback needs, given the
// context the rollback runs under (past the pause, no longer cancellable
// by the request — see the rollback body), the Firecracker process being
// rolled back, and the live dirty bitmap Firecracker just exported: the
// revert bitmap and a sparse memory file holding the target-moment
// content of exactly those pages. cleanup removes them and runs however
// the rollback ends.
//
// A direct-write materializer instead writes the revert set straight into
// the process's guest memory and returns empty paths: the rollback request
// is then sent without a memory file and Firecracker skips the memory
// write-back.
type RevertMaterializer func(ctx context.Context, fcProc *fc.Process, liveBitmapPath string) (memPath string, revertBitmapPath string, cleanup func(), err error)

// RevertDirectTornError marks a direct-write revert materialization that
// failed after writing into guest memory. The paused VM then holds a mix of
// the current and the target moment — there is no pre-commit state to fall
// back to, so the rollback must be treated exactly like one that failed
// past Firecracker's commit point: the sandbox cannot continue and must be
// recreated.
type RevertDirectTornError struct{ Err error }

func (e RevertDirectTornError) Error() string {
	return fmt.Sprintf("direct revert left guest memory torn: %s", e.Err)
}

func (e RevertDirectTornError) Unwrap() error { return e.Err }

// RollbackTornError marks a rollback that failed after guest state had
// already moved: memory is (partly) at the target but the disk view or the
// resume is not. The sandbox cannot continue and must be recreated.
type RollbackTornError struct{ Err error }

// flushResult is one overlapped conntrack flush: how long the flush took
// and how it ended. The duration is measured inside the goroutine because
// PhaseTimings is not thread-safe; the join records it.
type flushResult struct {
	dur time.Duration
	err error
}

func (e RollbackTornError) Error() string {
	return fmt.Sprintf("rollback left the sandbox torn between two moments: %s", e.Err)
}

func (e RollbackTornError) Unwrap() error { return e.Err }

// RollbackInPlace rewinds the sandbox to a checkpoint without replacing the
// Firecracker process: FC writes back the revert set onto its live objects
// (cost proportional to the set), and the disk view is swapped underneath
// the live NBD mount inside the same pause window. All host resources —
// process, KVM fds, tap, network slot, NBD device — stay.
//
// The live dirty bitmap is exported and the revert files are materialized
// only after the pause: paused, the live set cannot grow, so the
// materialized content covers everything Firecracker will write back.
//
// Failures before the rollback's commit point resume the VM: the sandbox
// keeps running at its current state. Failures past it come back as
// RollbackTornError and only recreating the sandbox helps.
func (s *Sandbox) RollbackInPlace(
	ctx context.Context,
	snapfilePath string,
	materialize RevertMaterializer,
	layers []RestoreLayer,
	timings PhaseTimings,
) (e error) {
	fcProcess, fcOk := s.process.(*fc.Process)
	if !fcOk {
		return RollbackTornError{Err: errors.New("in-place rollback requires the firecracker backend")}
	}
	ctx, span := tracer.Start(ctx, "sandbox-rollback-in-place")
	defer span.End()

	if err := s.waitForRootfsSeal(ctx); err != nil {
		return err
	}
	if err := s.waitForMemorySeal(ctx); err != nil {
		return err
	}

	resetter, ok := s.Rootfs().(rootfs.ViewResetter)
	if !ok {
		return fmt.Errorf("rootfs provider %T cannot reset its view", s.Rootfs())
	}

	process := s.process

	rollbackPausedAt := time.Now()

	// From this point to the resume the rollback runs to completion on its
	// own merits: a client that times out or disconnects mid-way must not
	// decide a sandbox's fate. Cancelled mid-materialize, the direct-write
	// half would tear a healthy sandbox — half the revert set already in
	// guest memory; cancelled mid-pause, it could strand the VM paused. Real
	// failures still fail; only the request's cancellation stops counting
	// as one. Everything the request could interrupt safely — resolving
	// the disk view, opening the start memory source, waiting out a
	// memory seal — happened before the pause, with the VM still running.
	ctx = context.WithoutCancel(ctx)

	if err := timings.Timed("pause", func() error { return process.Pause(ctx) }); err != nil {
		return fmt.Errorf("failed to pause VM: %w", err)
	}

	// flushDone carries the overlapped conntrack flush's result once it has
	// been started (nil before that — see where it is set below).
	var flushDone chan flushResult

	// resumeOnError puts the VM back as it was, for failures that have not
	// touched guest state yet. A flush already started is waited out first:
	// a flush still running under resumed traffic would go on deleting
	// entries the resumed moment's flows create — neither the flush's
	// intent nor a state anything can reason about. Every path that
	// resumes the VM joins the flush before it; this is one of them.
	resumeOnError := func(err error) error {
		if flushDone != nil {
			if res := <-flushDone; res.err != nil {
				logger.L().Warn(ctx, "failed to flush conntrack during in-place rollback",
					logger.WithSandboxID(s.Runtime.SandboxID),
					zap.Error(res.err))
			}
		}

		if resumeErr := process.ResumeVM(context.WithoutCancel(ctx)); resumeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to resume VM: %w", resumeErr))
		}

		return err
	}

	liveBitmapPath := filepath.Join(filepath.Dir(snapfilePath), "live_bitmap.tmp")
	if err := timings.Timed("save_live_bitmap", func() error { return fcProcess.SaveDirtyBitmap(ctx, liveBitmapPath) }); err != nil {
		return resumeOnError(fmt.Errorf("failed to export live dirty bitmap: %w", err))
	}
	defer os.Remove(liveBitmapPath)

	// Where the restore's inputs came from — page cache or the disk. Both
	// halves read files with ordinary buffered reads: this process resolves
	// the revert set out of the ancestor chain's diff files, and Firecracker
	// then reads the materialized file back into guest memory. A warm cache
	// makes both nearly free, which is the normal case and also the reason
	// the numbers need a witness: a restore that quietly went to disk looks
	// exactly like one that did not, only slower. Without this counter
	// "recovery cost does not grow with chain depth" cannot be told apart
	// from "the chain happened to still be cached".
	selfBefore, selfOK := diskReadBytes(os.Getpid())

	materializeStart := time.Now()
	memfilePath, revertBitmapPath, cleanup, err := materialize(ctx, fcProcess, liveBitmapPath)
	timings.Mark("materialize", materializeStart)

	if mb, ok := diskReadSince(os.Getpid(), selfBefore, selfOK); ok {
		timings.SetMB("materialize_disk_read_mb", mb)
	}

	if err != nil {
		// Direct-write mode touched guest memory before failing: resuming
		// would run a VM that is half at the target. Treat it as torn.
		var torn RevertDirectTornError
		if errors.As(err, &torn) {
			return RollbackTornError{Err: fmt.Errorf("failed to materialize revert: %w", err)}
		}

		return resumeOnError(fmt.Errorf("failed to materialize revert files: %w", err))
	}
	defer cleanup()

	// The conntrack flush needs the VM paused but nothing else — neither
	// guest memory nor Firecracker, only netlink tables — and it drops the
	// tracked state of the sandbox's live connections. A path that still
	// resumes the sandbox at its current state must therefore not have
	// flushed: the resumed flows would re-enter conntrack from zero with
	// their NAT state gone. The start sits past the bitmap and materialize
	// halves, whose failures resume an untouched VM, and the flush runs
	// under Firecracker's rollback instead of serially. The one resume
	// left below it — a pre-commit Firecracker failure in file mode —
	// waits the flush out in resumeOnError before resuming, so no flush
	// ever runs under live traffic; what that path costs the sandbox's
	// connections is their conntrack state, on a sandbox that was failing
	// anyway.
	flushDone = make(chan flushResult, 1)
	go func() {
		// ctx here is already past the rollback's no-cancellation switch.
		start := time.Now()
		err := s.Slot.FlushConntrack(ctx)
		flushDone <- flushResult{dur: time.Since(start), err: err}
	}()

	// Firecracker is a separate process, so its reads of the materialized
	// file are charged to its own pid, not ours. This file was written
	// moments ago and is never fsynced — it is removed again by cleanup — so
	// a non-zero reading here means writeback beat the rollback to it.
	fcPid, fcPidErr := process.Pid()

	var (
		fcBefore uint64
		fcOK     bool
	)

	if fcPidErr == nil {
		fcBefore, fcOK = diskReadBytes(fcPid)
	}

	// The rollback endpoint distinguishes failures before its commit point
	// (VM untouched, resumable) from after (VM faulted).
	fcStart := time.Now()
	result, err := fcProcess.RollbackSnapshot(ctx, snapfilePath, memfilePath, revertBitmapPath)
	timings.Mark("fc_rollback", fcStart)

	if mb, ok := diskReadSince(fcPid, fcBefore, fcOK); ok {
		timings.SetMB("fc_rollback_disk_read_mb", mb)
	}

	if err != nil {
		if memfilePath == "" {
			// Direct-write mode: the revert set is already in guest memory, so
			// even a "resumable" Firecracker failure leaves the VM between two
			// moments. There is no pre-commit state to fall back to; only
			// tearing the sandbox down remains honest.
			return RollbackTornError{Err: fmt.Errorf("in-place rollback failed: %w", err)}
		}

		var faulted fc.RollbackFaultedError
		if errors.As(err, &faulted) {
			return RollbackTornError{Err: fmt.Errorf("in-place rollback failed: %w", err)}
		}

		return resumeOnError(fmt.Errorf("in-place rollback failed: %w", err))
	}

	// Firecracker measures its own half of the rollback and reports it. That
	// half is the bulk of the downtime, so surface the breakdown instead of
	// leaving the biggest phase as one opaque number.
	timings.SetUs("fc_validate", result.TimingsUs.Validate)
	timings.SetUs("fc_quiesce", result.TimingsUs.Quiesce)
	timings.SetUs("fc_memory", result.TimingsUs.Memory)
	timings.SetUs("fc_vcpus", result.TimingsUs.Vcpus)
	timings.SetUs("fc_gic", result.TimingsUs.Gic)
	timings.SetUs("fc_devices", result.TimingsUs.Devices)
	timings.SetUs("fc_total", result.TimingsUs.Total)

	telemetry.ReportEvent(ctx, fmt.Sprintf(
		"rolled back memory in place: %d pages, fc total %dus",
		result.RestoredPages, result.TimingsUs.Total,
	))

	// Disk view switch, inside the same pause window so disk and memory are
	// of the same instant. A failure here is past the memory rollback: the
	// guest is already at the target moment while the disk is not, so the
	// sandbox is torn and no resume happens.
	assembleStart := time.Now()
	device, err := s.assembleView(ctx, layers)
	timings.Mark("assemble_view", assembleStart)
	if err != nil {
		return RollbackTornError{Err: fmt.Errorf("failed to assemble checkpoint disk view: %w", err)}
	}

	if err := timings.Timed("reset_view", func() error { return resetter.ResetView(ctx, device, s.newCowPath()) }); err != nil {
		return RollbackTornError{Err: fmt.Errorf("failed to reset rootfs view: %w", err)}
	}

	// The quiescent moment for connection tracking: VM paused, no traffic
	// can re-create an entry the rollback invalidates. The flush only
	// touches netlink tables — neither guest memory nor Firecracker — so
	// it was started past the materialize half and ran under
	// Firecracker's rollback instead of serially; every path that
	// resumes the VM joins it first — this one for the happy path, the
	// one inside resumeOnError for the failures — so a flush never runs
	// under live traffic. The map behind PhaseTimings is not
	// thread-safe, so the goroutine measures and the join records.
	waitStart := time.Now()
	res := <-flushDone
	timings.SetUs("conntrack", uint64(res.dur.Microseconds()))
	timings.SetUs("conntrack_wait", uint64(time.Since(waitStart).Microseconds()))
	if res.err != nil {
		logger.L().Warn(ctx, "failed to flush conntrack during in-place rollback",
			logger.WithSandboxID(s.Runtime.SandboxID),
			zap.Error(res.err))
	}

	if err := timings.Timed("resume", func() error { return process.ResumeVM(ctx) }); err != nil {
		return RollbackTornError{Err: fmt.Errorf("failed to resume VM after rollback: %w", err)}
	}

	timings.Mark("frozen", rollbackPausedAt)

	return nil
}

// RestoreLayer is one sealed rootfs layer of the disk view a restore brings
// back, bottom to top: the file and the block offsets it holds.
type RestoreLayer struct {
	Path         string
	DirtyOffsets []int64
}

// RunCheckpointOperation excludes Pause for the entire store operation,
// including publication of the new memory base and disk view.
func (s *Sandbox) RunCheckpointOperation(operation func() error) error {
	s.checkpointMu.Lock()
	defer s.checkpointMu.Unlock()
	return operation()
}

func (s *Sandbox) OrdinarySnapshotEpoch() uint64 { return s.process.OrdinarySnapshotEpoch() }

func (s *Sandbox) SupportsLocalCheckpoints() bool { return s.process != nil }

// FirecrackerSupportsCheckpoints reports whether the sandbox's Firecracker has the snapshot API of local checkpoints.
func (s *Sandbox) FirecrackerSupportsCheckpoints() bool {
	return fc.FCSupportsCheckpoints(s.Config.FirecrackerConfig.FirecrackerPath(s.config))
}

// TrackDirtyPages reports whether the VM was started with dirty page tracking, which an incremental checkpoint needs.
func (s *Sandbox) TrackDirtyPages() bool {
	p := s.fcProcess()

	return p != nil && p.TrackDirtyPages()
}
