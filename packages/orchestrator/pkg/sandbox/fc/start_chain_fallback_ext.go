//go:build linux

package fc

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// noteStartChain counts a restored sandbox's start that leaves the pinned
// mount namespace chain for plain `unshare -m -- bash -c`, which copies the
// whole host mount table: reason is helper_unusable, mount_ns_setup,
// holder_gone or netns_open. Only the first of these was logged.
func noteStartChain(ctx context.Context, reason string) {
	fallback.Note(ctx, "fc.start_chain", reason)
}

// noteStartChainSteps counts a start through the pinned mount namespace that
// keeps a step the switches ask to leave out: the bash script instead of
// --prepare-vm (fc.prepare_vm), or nsenter and unshare instead of the helper
// entering the namespace itself (fc.direct_helper), because the helper at the
// path did not pass the probe.
func noteStartChainSteps(ctx context.Context, prepArgv []string, prepareVMOK, directOK bool) {
	if len(prepArgv) == 0 || !prepareVMEnabled() {
		return
	}
	if !prepareVMOK {
		fallback.Note(ctx, "fc.prepare_vm", "unsupported")

		return
	}
	if directHelperEnabled() && !directOK {
		fallback.Note(ctx, "fc.direct_helper", "unsupported")
	}
}

// mountNSHolderStarted is set once the mount namespace holder is set up.
var mountNSHolderStarted atomic.Bool

// orchestrator.helper.alive reports the helper processes of this package:
// with E2B_FC_SPAWNER on, how many spawners run out of how many there should
// be; once the mount namespace holder is set up, 1 while it runs. The holder
// is not started again: a holder made later would copy the host mounts of
// that moment, such as those of a template build, and keep them alive in its
// private namespace, so their unmount in the host would no longer free them.
// A node whose holder is gone starts every restored sandbox with plain
// unshare (counted as fc.start_chain holder_gone) until it restarts.
var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc").
	Int64ObservableGauge("orchestrator.helper.alive",
		metric.WithDescription("Helper processes that run: helper, and for the spawners also the places"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if fcSpawners > 0 {
				o.Observe(liveSpawners(), metric.WithAttributes(attribute.String("helper", "fc_spawner"), attribute.Int("of", fcSpawners)))
			}
			if mountNSHolderStarted.Load() {
				var alive int64
				if !pinnedMountNS.holderGone.Load() {
					alive = 1
				}
				o.Observe(alive, metric.WithAttributes(attribute.String("helper", "mount_ns_holder")))
			}

			return nil
		})))
