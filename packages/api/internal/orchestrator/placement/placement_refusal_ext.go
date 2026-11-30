package placement

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/e2b-dev/infra/packages/api/internal/orchestrator/nodemanager"
)

// The wait before a request tries again the nodes that all turned it away with
// ResourceExhausted: refusalBackoffBase doubling up to refusalBackoffMax, each
// wait a random time between half the value and the value.
var (
	refusalBackoffBase = 100 * time.Millisecond
	refusalBackoffMax  = 2 * time.Second
)

// refusalRound keeps the nodes that turned a create away with ResourceExhausted out
// of the next choices of the same request, until every node left has refused;
// the request then waits a backoff and tries them all again. Upstream chose
// again at once among all nodes, so a node that refuses fast (a huge page pool
// too small for the guest memory, a starting slot wait cut short with
// E2B_START_SLOT_WAIT_MS) could be chosen over and over with no pause until the
// deadline, while other nodes had room.
type refusalRound struct {
	refused map[string]struct{}
	rounds  int
}

func (r *refusalRound) add(nodeID string) {
	if r.refused == nil {
		r.refused = make(map[string]struct{})
	}
	r.refused[nodeID] = struct{}{}
}

// excluded returns the nodes the next choice must skip: those excluded for
// good, and those that refused in this round.
func (r *refusalRound) excluded(hard map[string]struct{}) map[string]struct{} {
	if len(r.refused) == 0 {
		return hard
	}
	all := make(map[string]struct{}, len(hard)+len(r.refused))
	for id := range hard {
		all[id] = struct{}{}
	}
	for id := range r.refused {
		all[id] = struct{}{}
	}

	return all
}

// exhausted reports whether some node refused in this round and every node not
// excluded for good has.
func (r *refusalRound) exhausted(nodes []*nodemanager.Node, hard map[string]struct{}) bool {
	if len(r.refused) == 0 {
		return false
	}
	for _, n := range nodes {
		_, isHard := hard[n.ID]
		_, isRefused := r.refused[n.ID]
		if !isHard && !isRefused {
			return false
		}
	}

	return true
}

// pending reports whether some node refused in this round.
func (r *refusalRound) pending() bool { return len(r.refused) > 0 }

// backoff ends the round: it waits, then lets every refused node be chosen
// again. It returns false when ctx ends first.
func (r *refusalRound) backoff(ctx context.Context) bool {
	d := refusalBackoffMax
	if r.rounds < 16 {
		d = min(refusalBackoffBase<<r.rounds, refusalBackoffMax)
	}
	r.rounds++
	r.refused = nil
	d = d/2 + rand.N(d/2+1)

	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
