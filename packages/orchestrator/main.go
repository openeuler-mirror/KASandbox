//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/factories"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/tcpfirewall"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/version"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
)

var commitSHA string

func main() {
	applyTestFlagOverrides()
	pregrowFDTable()

	factories.Run(factories.Options{
		Version:       version.Version,
		CommitSHA:     commitSHA,
		EgressFactory: defaultEgressFactory,
	})
}

func applyTestFlagOverrides() {
	if mode := os.Getenv("TESTS_MEMFILE_DIFF_DEDUP_MODE"); mode != "" {
		featureflags.OverrideJSONFlag(featureflags.MemfileDiffDedupFlag, ldvalue.FromJSONMarshal(map[string]any{
			"enabled":    true,
			"bestEffort": mode == "best_effort",
			"directIO":   mode == "direct_io",
		}))
	}
	if os.Getenv("TESTS_DISABLE_MEMFD") == "true" {
		featureflags.OverrideBoolFlag(featureflags.UseMemFdFlag, false)
	}

	// Offline / local overrides when LaunchDarkly is unavailable. use-sync-wp /
	// in-place / defer-memory-export need an FC that accepts use_sync_wp —
	// stock v1.14.4 and the FC of fc-versions (patch 0001) reject it, and a
	// resume with such an FC uses WP_ASYNC instead (Factory.resumeSandbox).
	// Prefetch harvest/consume + pause-wait-* are safe on 6.6.
	overrideBool := func(env string, flag featureflags.BoolFlag) {
		switch strings.ToLower(os.Getenv(env)) {
		case "1", "true", "yes", "on":
			featureflags.OverrideBoolFlag(flag, true)
		case "0", "false", "no", "off":
			featureflags.OverrideBoolFlag(flag, false)
		}
	}
	overrideBool("E2B_FF_USE_SYNC_WP", featureflags.UseSyncWPFlag)
	overrideBool("E2B_FF_IN_PLACE_CHECKPOINT", featureflags.InPlaceCheckpointFlag)
	overrideBool("E2B_FF_DEFER_MEMORY_EXPORT", featureflags.DeferMemoryExportFlag)
	overrideBool("E2B_FF_COLLAPSE_ENVD_HEAP", featureflags.CollapseEnvdHeapFlag)
	overrideBool("E2B_FF_PAUSE_RESUME_PREFETCH_HARVEST", featureflags.PauseResumePrefetchHarvestFlag)
	overrideBool("E2B_FF_PAUSE_RESUME_PREFETCH_CONSUME", featureflags.PauseResumePrefetchConsumeFlag)
	overrideBool("E2B_FF_PAUSE_WAIT_UPLOAD", featureflags.PauseWaitUploadFlag)
	overrideBool("E2B_FF_PAUSE_WAIT_PREFETCH_READY", featureflags.PauseWaitPrefetchReadyFlag)
	if src := os.Getenv("E2B_FF_RESUME_PREFETCH_SOURCE"); src != "" {
		featureflags.OverrideStringFlag(featureflags.ResumePrefetchSourceFlag, src)
	}

	// E2B_FF_OVERRIDES sets any flag by key, applied last, e.g.
	// {"use-memfd":true,"memory-prefetch-coalesce-max-mb":8}.
	if raw := os.Getenv("E2B_FF_OVERRIDES"); raw != "" {
		var overrides map[string]ldvalue.Value
		if err := json.Unmarshal([]byte(raw), &overrides); err != nil {
			log.Fatalf("invalid E2B_FF_OVERRIDES: %v", err)
		}
		for key, value := range overrides {
			if err := featureflags.ValidateFlagOverride(key, value); err != nil {
				log.Fatalf("invalid E2B_FF_OVERRIDES: %v", err)
			}
		}
		if !featureflags.OverridesApply() {
			log.Printf("E2B_FF_OVERRIDES ignored: LAUNCH_DARKLY_API_KEY is set")
		}
		for key, value := range overrides {
			featureflags.OverrideFlagByKey(key, value)
			if featureflags.OverridesApply() {
				log.Printf("feature flag override: %s=%s", key, value.JSONString())
			}
		}
	}
}

func defaultEgressFactory(_ context.Context, deps *factories.Deps) (*factories.EgressSetup, error) {
	fw := tcpfirewall.New(
		deps.Logger,
		deps.Config.NetworkConfig,
		deps.Sandboxes,
		deps.MeterProvider,
		deps.FeatureFlags,
	)

	return &factories.EgressSetup{
		Proxy: fw,
		Start: fw.Start,
		Close: fw.Close,
	}, nil
}

// E2B_FD_TABLE_PREGROW=N grows the orchestrator's file descriptor table to N
// slots once, at process start (default off).
//
// The kernel starts a process with a small descriptor table and doubles it
// each time a descriptor beyond the end is needed. In a multi-threaded process
// every doubling waits for a full RCU grace period while holding the table's
// resize lock, so every thread of the process that allocates a descriptor at
// that moment waits as well. After a restart the orchestrator's table grows
// from 128 to a few thousand slots during the first concurrent batch (sockets,
// memfds, uffds, NBD and TAP descriptors of a hundred sandboxes), and that
// batch pays for four doublings in a row. A descriptor duplicated onto slot
// N-1 and closed again leaves the table at N slots; the kernel never shrinks
// it, so the first batch finds the table already large enough. The cost is
// one grace period at start and a few tens of KiB of memory.
const fdTablePregrowEnv = "E2B_FD_TABLE_PREGROW"

// fdTablePregrowMin keeps a mistyped value from doing anything: the table
// starts at 64 slots, so a smaller target never grows it.
const fdTablePregrowMin = 64

func pregrowFDTable() {
	raw := os.Getenv(fdTablePregrowEnv)
	if raw == "" {
		return
	}

	slots, err := fdTablePregrowSlots(raw)
	if err != nil {
		log.Printf("%s ignored: %v", fdTablePregrowEnv, err)

		return
	}

	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err == nil && uint64(slots) > limit.Cur {
		slots = int(limit.Cur)
	}

	if err := growFDTable(slots); err != nil {
		log.Printf("%s=%d: growing the descriptor table failed, it grows on demand as before: %v", fdTablePregrowEnv, slots, err)

		return
	}

	log.Printf("%s: descriptor table grown to hold %d descriptors", fdTablePregrowEnv, slots)
}

func fdTablePregrowSlots(raw string) (int, error) {
	slots, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("not a number: %q", raw)
	}

	if slots < fdTablePregrowMin {
		return 0, fmt.Errorf("%d is below %d", slots, fdTablePregrowMin)
	}

	return slots, nil
}

// growFDTable makes descriptor slots-1 exist for a moment, so the table holds
// at least slots descriptors afterwards. It leaves the table alone when
// descriptor slots-1 is already open: dup3 would close that descriptor first,
// and whoever owns it would lose it without notice.
func growFDTable(slots int) error {
	src, err := unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/null: %w", err)
	}
	defer unix.Close(src)

	high := slots - 1
	if high <= src {
		return nil
	}

	if _, err := unix.FcntlInt(uintptr(high), unix.F_GETFD, 0); err == nil {
		return fmt.Errorf("descriptor %d is already open", high)
	}

	if err := unix.Dup3(src, high, unix.O_CLOEXEC); err != nil {
		return fmt.Errorf("dup3 to %d: %w", high, err)
	}

	return unix.Close(high)
}
