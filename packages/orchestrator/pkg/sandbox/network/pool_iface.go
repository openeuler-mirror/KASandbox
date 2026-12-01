//go:build linux

package network

import (
	"context"
	"time"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

// PoolInterface abstracts the network slot pool so v1 (*Pool) and v2 pools can
// be swapped. The existing *Pool already satisfies this interface.
type PoolInterface interface {
	Get(ctx context.Context, network *orchestrator.SandboxNetworkConfig, class EgressClass) (*Slot, error)
	ReturnAsync(ctx context.Context, slot *Slot, releasedFn ReleaseNotify, returnDelay time.Duration) error
	Close(ctx context.Context) error
}

// DeniedSlotPool is a pool that keeps deny-egress slots for throwaways
// (E2B_HARVEST_DENIED_SLOTS, see Pool.GetDenied). The v2 pool does not
// implement it, and its throwaways take slots with Get.
type DeniedSlotPool interface {
	PoolInterface
	GetDenied(ctx context.Context, class EgressClass) (*Slot, error)
}

var _ DeniedSlotPool = (*Pool)(nil)
