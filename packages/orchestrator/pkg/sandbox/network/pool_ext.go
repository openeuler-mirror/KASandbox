//go:build linux

package network

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
)

// E2B_NETWORK_POOL_QUIET_MS=N makes the refill workers, while the new-slot pool
// still holds at least a quarter of its capacity, wait until no slot has been
// taken or returned for the last N milliseconds before building another.
// Building a slot creates a netns, a veth and a tap and moves the devices into
// the netns, all waiting for RCU grace periods under rtnl; run alongside a
// burst of starts and pauses, it puts every other operation that needs rtnl
// behind it. 0 or unset refills on every take, as before.
var poolQuiet = func() time.Duration {
	ms, err := strconv.Atoi(os.Getenv("E2B_NETWORK_POOL_QUIET_MS"))
	if err != nil || ms < 0 {
		return 0
	}

	return time.Duration(ms) * time.Millisecond
}()

// E2B_HARVEST_DENIED_SLOTS=1 keeps the slots of the prefetch harvest
// throwaways in their deny-egress state from one throwaway to the next. A
// throwaway denies egress on its slot, and recycle resets the rules as soon as
// it has exited: two nftables commits per harvest, three when the original
// sandbox had rules, and with E2B_FW_PER_OP_CONN as many socket closes, in a
// netns that the next throwaway commits to moments later. A close holds that
// netns's commit_mutex across an RCU grace period, and a commit to it waits
// for the mutex holding the global nfnl_lock, so every nftables commit on the
// node stopped for seconds while Firecracker exits piled up. With the switch
// the throwaway takes its slot without the original's rules, recycle puts a
// slot that still denies egress into a queue of its own instead of resetting
// it, and the next throwaway takes it from there without any nftables commit
// or socket close. Get never takes from the queue, and a queued slot keeps
// firewallCustomRules, so it is still reset when it goes back to the reused
// pool. The queue holds E2B_HARVEST_MAX_CONCURRENT slots, or 64 when that is
// not set. Only the v1 pool has the queue.
var harvestDeniedSlots = os.Getenv("E2B_HARVEST_DENIED_SLOTS") == "1"

// HarvestDeniedSlots reports whether E2B_HARVEST_DENIED_SLOTS is on.
func HarvestDeniedSlots() bool { return harvestDeniedSlots }

const defaultDeniedSlotsSize = 64

// deniedSlotsSize is the capacity of the deny-egress queue: one slot for each
// harvest that may run at once.
func deniedSlotsSize() int {
	n, err := strconv.Atoi(os.Getenv("E2B_HARVEST_MAX_CONCURRENT"))
	if err != nil || n <= 0 {
		return defaultDeniedSlotsSize
	}

	return n
}

// lastSlotActivity is the last slot take or return time, in nanoseconds since
// slotActivityBase on the monotonic clock, so that a step of the wall clock
// does not move the quiet period; 0 means none yet.
var (
	slotActivityBase = time.Now()
	lastSlotActivity atomic.Int64
)

func markSlotActivity() {
	if poolQuiet > 0 {
		lastSlotActivity.Store(int64(time.Since(slotActivityBase)))
	}
}

// poolQuietRecheck bounds each sleep of waitQuiet, so that a burst that drains
// the new-slot pool while the refill waits is noticed within this time instead
// of after the whole quiet period.
const poolQuietRecheck = 50 * time.Millisecond

// waitQuiet waits before a refill until slot takes and returns on the node die
// down; it does not wait when the new-slot pool is empty or below a quarter of
// its capacity. It returns false when the pool closes or ctx is done.
func (p *Pool) waitQuiet(ctx context.Context) bool {
	for poolQuiet > 0 && len(p.newSlots) > 0 && len(p.newSlots) >= cap(p.newSlots)/4 {
		last := lastSlotActivity.Load()
		idle := time.Since(slotActivityBase) - time.Duration(last)
		if last == 0 || idle >= poolQuiet {
			break
		}

		select {
		case <-p.done:
			return false
		case <-ctx.Done():
			return false
		case <-time.After(min(poolQuiet-idle, poolQuietRecheck)):
		}
	}

	return true
}

// GetDenied gets a slot for a throwaway that denies all egress. It takes a
// slot that still denies egress from the deny-egress queue when there is one
// (E2B_HARVEST_DENIED_SLOTS), touching no nftables state; otherwise it gets a
// slot without user rules like Get, and the caller denies egress on it (see
// Slot.EgressDenied).
func (p *Pool) GetDenied(ctx context.Context, class EgressClass) (*Slot, error) {
	select {
	case <-p.done:
		return nil, ErrClosed
	case slot := <-p.deniedSlots:
		markSlotActivity()
		acquiredSlots.Add(ctx, 1, metric.WithAttributes(attribute.String("pool", "denied")))
		telemetry.ReportEvent(ctx, "deny-egress network slot")

		// The rules stay; only the DSCP class can differ between tenants.
		if err := slot.applyEgressDSCP(ctx, p.config.EgressDSCP(class)); err != nil {
			// Never handed out, so nobody listens for the release notification.
			if rerr := p.ReturnAsync(context.WithoutCancel(ctx), slot, func(context.Context, string) {}, 0); rerr != nil {
				logger.L().Error(ctx, "failed to return slot to the pool", zap.Error(rerr), zap.Int("slot_index", slot.Idx))
			}

			return nil, fmt.Errorf("error setting slot egress DSCP for %s: %w", class, err)
		}

		return slot, nil
	default:
	}

	// The caller denies egress on the slot right away, a commit to its
	// namespace, so the slot keeps its sticky firewall socket.
	return p.get(ctx, nil, class, false)
}

// tryQueueDenied puts a slot that still denies egress into the deny-egress
// queue, under the same lock as tryReuse. It reports false with a nil cause
// when the switch is off, the slot does not deny egress or the queue is full.
func (p *Pool) tryQueueDenied(ctx context.Context, slot *Slot) (queued bool, cause error) {
	if p.deniedSlots == nil || !slot.EgressDenied() {
		return false, nil
	}

	// Once queued, the slot can be taken at once.
	slot.holdTap(ctx)

	p.closeMu.RLock()
	defer p.closeMu.RUnlock()

	if p.closed {
		return false, ErrClosed
	}

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-p.done:
		return false, ErrClosed
	case p.deniedSlots <- slot:
		returnedSlotCounter.Add(ctx, 1)

		return true, nil
	default:
		return false, nil
	}
}

// drainDenied empties the deny-egress queue for Close.
func (p *Pool) drainDenied() []*Slot {
	var slots []*Slot
	for {
		select {
		case slot := <-p.deniedSlots:
			slots = append(slots, slot)
		default:
			return slots
		}
	}
}

// Get takes a slot for a tenant. A slot handed to a tenant without rules
// releases its sticky firewall socket (E2B_FW_STICKY_CONN): nothing was
// committed for the tenant, and the slot is not reset when it comes back, so
// the next commit to its namespace is the tenant's own update or the next
// tenant's Get, ReturnDelay later at the earliest.
func (p *Pool) Get(ctx context.Context, network *orchestrator.SandboxNetworkConfig, class EgressClass) (*Slot, error) {
	return p.get(ctx, network, class, true)
}

// releaseIdleSticky releases, for a Get with releaseIdle, the sticky firewall
// socket of a slot without custom rules. ConfigureInternet marks custom rules
// before it commits them.
func releaseIdleSticky(slot *Slot, releaseIdle bool) {
	if releaseIdle && stickyConnActive() && slot.Firewall != nil && !slot.firewallCustomRules.Load() {
		slot.Firewall.releaseSticky()
	}
}

// createUnpooledSlot builds a slot for Get when pre-warming is off: Populate
// then closes newSlots without filling it, and template builds and the
// prefetch harvest throwaways still take pool slots on CNI nodes.
func (p *Pool) createUnpooledSlot(ctx context.Context) (*Slot, error) {
	s, err := p.createNetworkSlot(ctx)
	if err != nil {
		return nil, err
	}
	acquiredSlots.Add(ctx, 1, metric.WithAttributes(attribute.String("pool", "new")))
	telemetry.ReportEvent(ctx, "new network slot")

	return s, nil
}

// newDeniedSlots returns the queue of slots that still deny egress, for the
// next throwaway (E2B_HARVEST_DENIED_SLOTS); nil without the switch.
func newDeniedSlots() chan *Slot {
	if !harvestDeniedSlots {
		return nil
	}

	return make(chan *Slot, deniedSlotsSize())
}

// recycleDenied keeps a returned slot that still denies egress for the next
// throwaway instead of resetting it (E2B_HARVEST_DENIED_SLOTS); a full queue
// resets it as usual. done reports whether recycle is over, with err.
func (p *Pool) recycleDenied(ctx context.Context, slot *Slot) (done bool, err error) {
	queued, cause := p.tryQueueDenied(ctx, slot)
	if queued {
		return true, nil
	}
	if cause != nil {
		return true, p.cleanupWith(ctx, slot, cause)
	}

	return false, nil
}
