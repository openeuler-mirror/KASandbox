//go:build linux

package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/artifact"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/cgroup"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestShouldDeferFCExitUsesRecentPeak(t *testing.T) { //nolint:paralleltest // mutates package-level state
	keepPauseState(t)

	reset := func() {
		pausesInFlight.Store(0)
		storePausePeak(0, time.Time{})
	}

	deferFCExit, deferFCExitMin = true, 16

	// The last pause of a 100-wide burst stops after the others have finished:
	// the recent peak still defers it.
	reset()
	for range 100 {
		pauseStarted()
	}
	for range 99 {
		pauseFinished()
	}
	assert.True(t, shouldDeferFCExit())

	// Once the burst is older than the window only the current count matters.
	peak, _ := loadPausePeak()
	storePausePeak(peak, time.Now().Add(-2*pauseBurstWindow))
	assert.False(t, shouldDeferFCExit())

	// A 10-wide burst stays below the threshold.
	reset()
	for range 10 {
		pauseStarted()
	}
	assert.False(t, shouldDeferFCExit())

	// Without E2B_PAUSE_DEFER_FC_EXIT nothing is deferred.
	deferFCExit = false
	reset()
	for range 100 {
		pauseStarted()
	}
	assert.False(t, shouldDeferFCExit())
}

// A batch that starts just inside the window of a higher batch peaks lower, so
// its starts do not take the peak. Its stops run after the old window expires,
// when only a few of its pauses are still in flight; they must still defer.
func TestShouldDeferFCExitAfterLowerBurstInWindow(t *testing.T) { //nolint:paralleltest // mutates package-level state
	keepPauseState(t)

	deferFCExit, deferFCExitMin = true, 16
	pausesInFlight.Store(0)
	storePausePeak(54, time.Now().Add(-pauseBurstWindow+200*time.Millisecond))

	for range 49 {
		pauseStarted()
	}
	for range 37 {
		pauseFinished()
	}
	time.Sleep(300 * time.Millisecond)

	assert.True(t, shouldDeferFCExit(), "the last stops of the lower batch must defer")

	// A batch that stays below the threshold does not restart the window.
	pausesInFlight.Store(0)
	storePausePeak(54, time.Now().Add(-pauseBurstWindow+200*time.Millisecond))
	for range 10 {
		pauseStarted()
	}
	time.Sleep(300 * time.Millisecond)
	assert.False(t, shouldDeferFCExit())
}

// A stop that does not defer waits for the exit until the burst arrives or,
// when bounded, until the bound passes; a quick exit is still waited for.
func TestAwaitExitOrDefer(t *testing.T) {
	t.Parallel()

	never := make(chan struct{})

	// A slow exit with a 20 ms bound: the stop defers after the bound.
	exited := make(chan error, 1)
	begin := time.Now()
	_, done := awaitExitOrDefer(exited, never, 20*time.Millisecond)
	assert.False(t, done)
	assert.GreaterOrEqual(t, time.Since(begin), 20*time.Millisecond)

	// An exit within the bound is waited for and its error returned.
	exited = make(chan error, 1)
	exitErr := errors.New("exit status 1")
	exited <- exitErr
	waitErr, done := awaitExitOrDefer(exited, never, time.Second)
	assert.True(t, done)
	require.ErrorIs(t, waitErr, exitErr)

	// The burst defers at once, with or without a bound.
	burst := make(chan struct{})
	close(burst)
	_, done = awaitExitOrDefer(make(chan error, 1), burst, 0)
	assert.False(t, done)

	// Without a bound a slow exit is waited for in full.
	exited = make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		exited <- nil
	}()
	begin = time.Now()
	waitErr, done = awaitExitOrDefer(exited, never, 0)
	assert.True(t, done)
	require.NoError(t, waitErr)
	assert.GreaterOrEqual(t, time.Since(begin), 50*time.Millisecond)
}

// Pauses that start at once refresh the peak concurrently, here while stops
// read it. The peak must end at the largest count, also when the burst begins
// after the window expired and every start may take the refresh branch, and a
// stop after the burst must still see it.
func TestPausePeakOfConcurrentStarts(t *testing.T) { //nolint:paralleltest // mutates package-level state
	keepPauseState(t)

	const starts, rounds = 64, 200

	for round := range rounds {
		begin := time.Now()
		pausesInFlight.Store(0)
		if round%2 == 0 {
			// A fresh window: every start passes the count comparison.
			storePausePeak(0, begin)
		} else {
			// An expired window with a higher peak: starts refresh only
			// until the first of them has.
			storePausePeak(10*starts, time.Now().Add(-2*pauseBurstWindow))
		}
		deferFCExit, deferFCExitMin = true, starts

		release := make(chan struct{})
		var wg sync.WaitGroup
		for range starts {
			wg.Go(func() {
				<-release
				pauseStarted()
			})
		}
		for range 4 {
			wg.Go(func() {
				<-release
				shouldDeferFCExit()
			})
		}
		close(release)
		wg.Wait()

		peak, at := loadPausePeak()
		if !assert.Equal(t, int64(starts), peak, "round %d", round) {
			return
		}
		assert.False(t, at.Before(begin), "round %d: the peak keeps an old time", round)

		for range starts {
			pauseFinished()
		}
		assert.True(t, shouldDeferFCExit(), "round %d: a stop after the burst must see its peak", round)
		deferFCExitMin = starts + 1
		assert.False(t, shouldDeferFCExit(), "round %d", round)
	}
}

// The first pause of a batch stops before the others have started: it does not
// defer, but the start that brings the count to the threshold tells it to
// defer the rest of its wait.
func TestFCExitDeferralSignalsBurst(t *testing.T) { //nolint:paralleltest // mutates package-level state
	keepPauseState(t)

	reset := func() {
		pausesInFlight.Store(0)
		storePausePeak(0, time.Time{})
		resetPauseBurst()
	}

	deferFCExit, deferFCExitMin = true, 16

	reset()
	pauseStarted()
	deferNow, burst := fcExitDeferral()
	if !assert.False(t, deferNow) || !assert.NotNil(t, burst) {
		return
	}

	// A second stop that does not defer waits on the same channel.
	_, burst2 := fcExitDeferral()
	assert.Equal(t, burst, burst2)

	for range 14 {
		pauseStarted()
	}
	assert.False(t, isClosed(burst), "15 pauses in flight are below the threshold")

	pauseStarted()
	assert.True(t, isClosed(burst), "the 16th pause start must signal the burst")

	// Stops from now on defer at once, and further starts close nothing.
	deferNow, burst = fcExitDeferral()
	assert.True(t, deferNow)
	assert.Nil(t, burst)
	pauseStarted()

	// After the burst has passed, a lone stop gets a new channel.
	reset()
	pauseStarted()
	deferNow, burst = fcExitDeferral()
	if !assert.False(t, deferNow) || !assert.NotNil(t, burst) {
		return
	}
	assert.False(t, isClosed(burst))

	// Without E2B_PAUSE_DEFER_FC_EXIT a stop neither defers nor waits for a
	// burst.
	deferFCExit = false
	reset()
	deferNow, burst = fcExitDeferral()
	assert.False(t, deferNow)
	assert.Nil(t, burst)
}

// A stop that decides while the pauses of a batch start must either defer at
// once or get a channel that the start reaching the threshold closes.
func TestFCExitDeferralDoesNotMissConcurrentBurst(t *testing.T) { //nolint:paralleltest // mutates package-level state
	keepPauseState(t)

	const starts, rounds = 16, 500

	deferFCExit, deferFCExitMin = true, starts
	for round := range rounds {
		pausesInFlight.Store(0)
		storePausePeak(0, time.Time{})
		resetPauseBurst()

		release := make(chan struct{})
		var wg sync.WaitGroup
		for range starts {
			wg.Go(func() {
				<-release
				pauseStarted()
			})
		}

		type decision struct {
			deferNow bool
			burst    <-chan struct{}
		}
		decided := make(chan decision, 4)
		for range 4 {
			wg.Go(func() {
				<-release
				deferNow, burst := fcExitDeferral()
				decided <- decision{deferNow, burst}
			})
		}
		close(release)
		wg.Wait()
		close(decided)

		for d := range decided {
			if !d.deferNow && !assert.True(t, isClosed(d.burst), "round %d: a stop missed the burst", round) {
				return
			}
		}
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func resetPauseBurst() {
	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()

	pauseBurst = nil
}

// keepPauseState restores the switches and the pause counters when the test
// ends.
func keepPauseState(t *testing.T) {
	t.Helper()

	oldDefer, oldMin := deferFCExit, deferFCExitMin
	oldInFlight := pausesInFlight.Load()
	oldPeak, oldPeakAt := loadPausePeak()
	t.Cleanup(func() {
		deferFCExit, deferFCExitMin = oldDefer, oldMin
		pausesInFlight.Store(oldInFlight)
		storePausePeak(oldPeak, oldPeakAt)
		resetPauseBurst()
	})
}

func storePausePeak(peak int64, at time.Time) {
	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()

	pausePeak, pausePeakAt = peak, at
}

type stopRecordingMemory struct {
	uffd.MemoryBackend

	stopped atomic.Bool
}

func (m *stopRecordingMemory) Stop() error {
	m.stopped.Store(true)

	return nil
}

type pathRootfs struct {
	rootfs.Provider

	path string
}

func (r pathRootfs) Path() (string, error) { return r.path, nil }

// A resume whose Firecracker never started, here because cmd.Start fails to
// exec the start chain, registered the sandbox stop before the start: the stop
// must not wait for an exit that nothing records, and must still stop uffd.
func TestStopOfSandboxWhoseFirecrackerNeverStarted(t *testing.T) { //nolint:paralleltest // sets PATH and TMPDIR, mutates package-level state
	keepPauseState(t)

	for _, tc := range []struct {
		name      string
		deferExit bool
		deferMin  int64
	}{
		{"waiting for the exit", false, 0},
		{"deferring the exit", true, 0},
		{"waiting for the exit until a burst of pauses", true, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deferFCExit, deferFCExitMin = tc.deferExit, tc.deferMin
			pausesInFlight.Store(0)
			storePausePeak(0, time.Time{})
			resetPauseBurst()

			dir := t.TempDir()
			// The start chain begins with unshare from PATH; this one cannot be
			// executed, so cmd.Start fails with an exec format error.
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "unshare"), []byte("not a program\n"), 0o755))
			t.Setenv("PATH", bin)
			t.Setenv("TMPDIR", dir)

			config := cfg.BuilderConfig{
				FirecrackerVersionsDir: filepath.Join(dir, "fc"),
				HostKernelsDir:         filepath.Join(dir, "kernels"),
				StorageConfig:          storage.Config{SandboxCacheDir: dir},
			}
			versions := fc.Config{FirecrackerVersion: "v0", KernelVersion: "vmlinux-0"}
			for _, path := range []string{
				filepath.Join(config.FirecrackerVersionsDir, versions.FirecrackerVersion, utils.TargetArch(), artifact.FirecrackerBinaryName),
				filepath.Join(config.HostKernelsDir, versions.KernelVersion, utils.TargetArch(), artifact.KernelFileName),
			} {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, nil, 0o755))
			}

			slot, err := network.NewSlot("test", 1, network.Config{}, network.NoopEgressProxy{})
			require.NoError(t, err)
			files := storage.CachePaths{}.NewSandboxFiles("test")

			p, err := fc.NewProcess(t.Context(), context.WithoutCancel(t.Context()), config, slot, files, versions,
				pathRootfs{path: filepath.Join(dir, "rootfs")}, fc.RootfsPaths{TemplateVersion: 2})
			require.NoError(t, err)

			err = p.Resume(t.Context(), sbxlogger.SandboxMetadata{SandboxID: "test"}, filepath.Join(dir, "uffd.sock"),
				nil, make(chan struct{}), nil, cgroup.NoCgroupFD, false, false, fc.RateLimiterConfig{}, fc.RateLimiterConfig{})
			require.ErrorContains(t, err, "error starting fc process")
			require.ErrorContains(t, err, "exec format error")

			memory := &stopRecordingMemory{}
			cleanup := NewCleanup()
			s := &Sandbox{
				Resources: &Resources{memory: memory},
				Metadata:  &Metadata{Runtime: RuntimeMetadata{SandboxID: "test"}},
				process:   p,
				cleanup:   cleanup,
				Checks:    &Checks{},
			}

			// Like the stop the resume registers, run by Cleanup.Run with a
			// context that is never canceled.
			stopped := make(chan error, 1)
			go func() { stopped <- s.Stop(context.WithoutCancel(t.Context())) }()

			select {
			case err := <-stopped:
				require.ErrorContains(t, err, "fc process not started")
			case <-time.After(10 * time.Second):
				t.Fatal("the sandbox stop waited for the exit of a Firecracker that never started")
			}

			// The gate for the cgroup, slot and device release opens.
			gateOpen := make(chan struct{})
			go func() {
				cleanup.waitFCExit(context.WithoutCancel(t.Context()))
				close(gateOpen)
			}()
			select {
			case <-gateOpen:
			case <-time.After(10 * time.Second):
				t.Fatal("the release of the sandbox resources still waits for the exit")
			}
			require.Eventually(t, memory.stopped.Load, 10*time.Second, 10*time.Millisecond)
		})
	}
}
