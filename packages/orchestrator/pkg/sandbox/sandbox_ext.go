//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/template"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
)

// sharedGuestMemoryWarning logs once that the flags asking for shared guest
// memory are ignored.
var sharedGuestMemoryWarning sync.Once

// sharedGuestMemoryRecheck bounds how often the kernel check is run again.
const sharedGuestMemoryRecheck = 5 * time.Second

var sharedGuestMemoryCheck struct {
	check atomic.Pointer[func() error]

	mu  sync.Mutex
	at  time.Time
	err error
}

// SetSharedGuestMemoryCheck registers check, the check of the running kernel
// that a resume sharing guest memory (the memfd backend, uffd-minor) needs,
// with startErr, what it found at start. On a kernel that lacks the hugetlb
// fault mutex fix and its live patch, UFFDIO_CONTINUE and a UFFDIO_COPY into
// the shared memfd can both leave a vCPU asleep on a page cache folio lock;
// private hugetlb pages never enter the page cache, so a resume there keeps
// guest memory private and installs pages with UFFDIO_COPY, whatever the
// flags say. A resume that would share guest memory runs the check again, at
// most every sharedGuestMemoryRecheck, whatever it found at start: the
// klp_uffd_hash live patch can be enabled after the start, which no longer
// takes a restart, or replaced (an atomic-replace cumulative patch without
// it) or disabled while the orchestrator runs. Sandboxes already resumed keep
// what they have. Call it before the first resume.
func SetSharedGuestMemoryCheck(check func() error, startErr error) {
	c := &sharedGuestMemoryCheck
	c.mu.Lock()
	c.at, c.err = time.Now(), startErr
	c.mu.Unlock()
	c.check.Store(&check)
}

// sharedGuestMemoryRecheckErr returns the latest result of the registered
// check, run again when it is older than sharedGuestMemoryRecheck, and logs
// when the answer changes.
func sharedGuestMemoryRecheckErr(ctx context.Context) error {
	p := sharedGuestMemoryCheck.check.Load()
	if p == nil {
		return nil
	}

	c := &sharedGuestMemoryCheck
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < sharedGuestMemoryRecheck {
		return c.err
	}
	err := (*p)()
	switch {
	case err != nil && c.err == nil:
		logger.L().Error(ctx, "the kernel no longer passes the hugetlb fault mutex check: later resumes keep guest memory private "+
			"and install pages with UFFDIO_COPY, whatever use-memfd and uffd-minor say", zap.Error(err))
	case err == nil && c.err != nil:
		logger.L().Warn(ctx, "the kernel passes the hugetlb fault mutex check again: use-memfd and uffd-minor take effect")
	}
	c.at, c.err = time.Now(), err

	return err
}

// warnSharedGuestMemoryDisabled logs once that the use-memfd and uffd-minor
// flags are ignored, why, and what lets them take effect.
func warnSharedGuestMemoryDisabled(ctx context.Context, reason error) {
	sharedGuestMemoryWarning.Do(func() {
		logger.L().Warn(ctx, "use-memfd and uffd-minor are ignored: guest memory stays private and pages are "+
			"installed with UFFDIO_COPY; to use them, run a kernel with the hugetlb fault mutex fix 0217c7fb4de4 "+
			"or enable a live patch named klp_uffd_hash that carries it (checked again before resumes, at most every 5 s)",
			zap.Error(reason))
	})
}

// WithNodeMirrorIf reads, when on, the template memory through the per-node
// mirror when it is enabled. Only for creates from a template: a snapshot is
// resumed once, and mirroring it would take the mirror from the template.
func WithNodeMirrorIf(on bool) ResumeOption {
	return func(o *resumeOptions) { o.nodeMirror = o.nodeMirror || on }
}

// E2B_THROWAWAY_SLOT_RETURN_NOW=1 returns the network slot of a throwaway
// resume (kept out of the live registry, so nothing routes to it) as soon as
// its Firecracker has exited, without network.ReturnDelay: that delay lets
// requests to the previous tenant drain, and a throwaway has none. In a burst
// of prefetch harvests the extra 3 s on every throwaway slot, after an exit
// already deferred, emptied the reused pool, and resumes waited seconds for
// new slots to be built.
var throwawaySlotReturnNow = os.Getenv("E2B_THROWAWAY_SLOT_RETURN_NOW") == "1"

// deniedFirstPool gives a throwaway that denies egress a slot from the pool's
// deny-egress queue first (E2B_HARVEST_DENIED_SLOTS). The throwaway passes no
// network config, so Get ignores it.
type deniedFirstPool struct {
	network.DeniedSlotPool
}

func (p deniedFirstPool) Get(ctx context.Context, _ *orchestrator.SandboxNetworkConfig, class network.EgressClass) (*network.Slot, error) {
	return p.GetDenied(ctx, class)
}

// ResumeSandbox resumes the sandbox from already saved template or snapshot.
// A resume whose Firecracker fails by itself before the VM runs
// (fc.StartExitError) is retried as a whole, E2B_FC_START_RETRIES times (see
// retryFCStart).
// IMPORTANT: You must Close() the sandbox after you are done with it.
func (f *Factory) ResumeSandbox(
	ctx context.Context,
	t template.Template,
	config *Config,
	runtime RuntimeMetadata,
	startedAt time.Time,
	endAt time.Time,
	apiConfigToStore *orchestrator.SandboxConfig,
	opts ...ResumeOption,
) (*Sandbox, error) {
	starting := resumesInFlight.Add(1)
	defer resumesInFlight.Add(-1)

	return retryFCStart(ctx, runtime.SandboxID, fcStartRetries(ctx), func(ctx context.Context, attempt int) (*Sandbox, error) {
		// A failed attempt runs its cleanup before it returns, so the next one starts from scratch. The per-start
		// counters are counted by the first attempt only.
		attemptOpts := append(opts[:len(opts):len(opts)], func(o *resumeOptions) {
			o.attempt, o.starting = attempt, starting
		})

		return f.resumeSandbox(ctx, t, config, runtime, startedAt, endAt, apiConfigToStore, attemptOpts...)
	})
}

// resumeOptionsExt holds the resume options this tree adds to resumeOptions.
type resumeOptionsExt struct {
	// nodeMirror reads the template memory through the per-node mirror (E2B_NUMA_TEMPLATE_MIRROR), for creates from a
	// template.
	nodeMirror bool
	// attempt counts the attempts of ResumeSandbox from 0 (see retryFCStart).
	attempt int
	// starting is the number of resumes in flight, this one included (see minorAllowed).
	starting int64
}

// mirror returns the template memory to read: through the per-node mirror for WithNodeMirror.
func (o *resumeOptions) mirror(memfile block.ReadonlyDevice, t template.Template) block.ReadonlyDevice {
	if !o.nodeMirror {
		return memfile
	}

	return block.WrapNodeMirror(memfile, t.Files().BuildID)
}

// resumeSlotSource returns the pool and the network config a resume takes its slot with. A throwaway that denies
// egress takes a slot of the pool's deny-egress queue without the original's rules (E2B_HARVEST_DENIED_SLOTS): the
// deny-egress chain replaces the whole chain, so those rules would only add a commit and a socket close in the slot
// netns. A throwaway gives its slot back without network.ReturnDelay (E2B_THROWAWAY_SLOT_RETURN_NOW).
func (f *Factory) resumeSlotSource(ropts *resumeOptions, nc *orchestrator.SandboxNetworkConfig) (network.PoolInterface, *orchestrator.SandboxNetworkConfig) {
	pool := f.networkPool
	if ropts.denyEgress && network.HarvestDeniedSlots() {
		nc = nil
		if p, ok := pool.(network.DeniedSlotPool); ok {
			pool = deniedFirstPool{p}
		}
	}
	if throwawaySlotReturnNow && ropts.skipLiveRegistration {
		pool = noReturnDelayPool{pool}
	}

	return pool, nc
}

// noReturnDelayPool returns slots without a return delay.
type noReturnDelayPool struct {
	network.PoolInterface
}

func (p noReturnDelayPool) ReturnAsync(ctx context.Context, slot *network.Slot, released network.ReleaseNotify, _ time.Duration) error {
	return p.PoolInterface.ReturnAsync(ctx, slot, released, 0)
}

// flushDeniedConntrack drops, for a resume that denies egress, the connections the slot may still track from the
// sandbox this one was copied from, whose guest sockets it holds: the deny-egress chain accepts the reply direction
// of tracked connections. It runs before the VM does.
func flushDeniedConntrack(ctx context.Context, ropts *resumeOptions, slot *network.Slot) error {
	if !ropts.denyEgress {
		return nil
	}
	if err := slot.FlushNamespaceConntrack(ctx); err != nil {
		return fmt.Errorf("failed to flush conntrack for resumed sandbox: %w", err)
	}
	telemetry.ReportEvent(ctx, "flushed conntrack for resumed sandbox")

	return nil
}

// resumeMemfd reports whether a resume backs the guest memory with a memfd, and tells fcUffd whether to install
// the pages with uffd-minor. uffd-minor needs the memfd as well: the handler writes the pages into it. A resume
// started while others are in flight keeps the memfd but copies the pages (see minorAllowed).
// A kernel that fails the check of SetSharedGuestMemoryCheck turns both off. The flags come first: only then are
// the kernel and the Firecracker binary looked at.
func (f *Factory) resumeMemfd(ctx context.Context, runtime RuntimeMetadata, config *Config, fcUffd *uffd.Uffd, starting int64) bool {
	ld := sandboxLDContext(runtime, config)
	useMinor := f.featureFlags.BoolFlag(ctx, featureflags.UffdMinorFlag, ld)
	useMemfd := useMinor || f.featureFlags.BoolFlag(ctx, featureflags.UseMemFdFlag, ld)
	privateBecause := "flags"
	if useMemfd {
		if err := sharedGuestMemoryRecheckErr(ctx); err != nil {
			warnSharedGuestMemoryDisabled(ctx, err)
			useMinor, useMemfd = false, false
			privateBecause = "kernel"
		}
	}
	if useMemfd && !fc.FCSupportsMemfd(config.FirecrackerConfig.FirecrackerVersion, config.FirecrackerConfig.FirecrackerPath(f.config)) {
		useMemfd, privateBecause = false, "firecracker"
	}
	minor := useMemfd && useMinor && minorAllowed(starting)
	fcUffd.SetSharedGuestMemory(minor)
	countResumeMemoryMode(ctx, useMemfd, useMinor, minor, privateBecause) // resume_mode_ext.go

	return useMemfd
}

var syncWPUnsupportedWarned sync.Once

// resumeSyncWP is the use-sync-wp flag of a resume, kept only when the
// Firecracker binary takes use_sync_wp (fc.FCSupportsSyncWP). The Firecracker of
// this tree has none, and a snapshot load that asks for it fails, every resume
// of every sandbox the flag reaches; without it the resume uses WP_ASYNC, the
// default, and so do the features built on it (in-place checkpoint, tracker
// dirty pages, deferred memory export). The binary is read only when the flag
// is on.
func (f *Factory) resumeSyncWP(ctx context.Context, flagOn bool, config *Config) bool {
	if !flagOn {
		return false
	}
	fcPath := config.FirecrackerConfig.FirecrackerPath(f.config)
	if fc.FCSupportsSyncWP(fcPath) {
		return true
	}
	fallback.Note(ctx, "sandbox.sync_wp", "firecracker")
	syncWPUnsupportedWarned.Do(func() {
		logger.L().Warn(ctx, "use-sync-wp is on but the Firecracker binary has no use_sync_wp, resuming with WP_ASYNC",
			zap.String("firecracker", fcPath))
	})

	return false
}

// fcExitDeferral reports whether a stop leaves the Firecracker exit to the
// background right away, and otherwise the channel closed when a burst of
// pauses starts (E2B_PAUSE_DEFER_FC_EXIT); a sandbox without cleanup does not
// defer.
func (s *Sandbox) fcExitDeferral() (<-chan struct{}, bool) {
	if s.cleanup == nil {
		return nil, false
	}
	deferNow, burst := fcExitDeferral()

	return burst, deferNow
}

// memoryExportContext runs the memory export of a pause on the sandbox's home
// node, and lets an in-place checkpoint splice without the bound
// (E2B_INPLACE_SPLICE_UNBOUNDED).
func (s *Sandbox) memoryExportContext(ctx context.Context, maintainSandbox bool) context.Context {
	ctx = s.numaHome.With(ctx)
	if maintainSandbox && inPlaceSpliceUnbounded {
		ctx = block.WithSpliceUnbounded(ctx)
	}

	return ctx
}

// exportSkipBase returns the device whose blocks the memfd export leaves out
// where they still match (memfd-export-skip-unchanged), or nil. With the
// background copy the comparison runs there, off the Pause. Dedup compares the
// same pages page by page, so the blocks are not compared twice.
func (s *Sandbox) exportSkipBase(ctx context.Context, memfd *block.Memfd, keepMemfdOpen bool, dedupBase, originalMemfile block.ReadonlyDevice) block.ReadonlyDevice {
	if memfd == nil || (keepMemfdOpen && !inPlaceSkipUnchanged) || dedupBase != nil ||
		!s.featureFlags.BoolFlag(ctx, featureflags.MemfdExportSkipUnchangedFlag, sandboxLDContext(s.Runtime, s.Config)) {
		return nil
	}

	return block.WithMirrorView(originalMemfile, s.Template.Files().BuildID)
}

// sandboxExt is embedded in Sandbox.
type sandboxExt struct {
	// numaHome is the NUMA node the bulk copies of this sandbox's memory run
	// on (E2B_NUMA_SPREAD_WORKERS); the zero value leaves them where the
	// scheduler puts them. Written once during resume, before the sandbox is
	// published; read-only afterwards.
	numaHome numaspread.Home
}

// memorySnapshotExt is embedded in MemorySnapshot.
type memorySnapshotExt struct {
	// expedite, when non-nil, lets the background comparison of the memory
	// export stop queueing for the slots it shares with other exports; see
	// ExpediteExport.
	expedite func()
}

// uffdHugePagesWait bounds the wait for the uffd handler's end after a failed
// start, which closes the uffd that Firecracker's snapshot load then fails on.
const uffdHugePagesWait = time.Second

// uffdHugePagesRefusal returns the uffd handler's error when it ended because
// the node has too few huge pages to reserve the guest memory
// (block.ErrHugePagesExhausted), so that the failed resume carries it and the
// server refuses the create as a full node; nil otherwise. Firecracker's own
// error for the snapshot load does not say why the uffd went away.
func uffdHugePagesRefusal(u *uffd.Uffd) error {
	if u == nil {
		return nil
	}
	select {
	case <-u.Exit().Done():
	case <-time.After(uffdHugePagesWait):
		return nil
	}
	if err := u.Exit().Error(); errors.Is(err, block.ErrHugePagesExhausted) {
		return err
	}

	return nil
}

// releaseStartFiles closes the parent's copies of the descriptors a VM process
// was to be started with (fc.Process.ReleaseStartFiles), for a process that
// never started. Taken as any, so that it also serves a VMM interface whose
// other implementations have no such descriptors and nothing to close.
func releaseStartFiles(process any) {
	if p, ok := process.(interface{ ReleaseStartFiles() }); ok {
		p.ReleaseStartFiles()
	}
}
