//go:build linux

package network

import (
	"context"
)

// DeniedSlotPool is a pool that keeps deny-egress slots for throwaways
// (E2B_HARVEST_DENIED_SLOTS, see Pool.GetDenied). The v2 pool does not
// implement it, and its throwaways take slots with Get.
type DeniedSlotPool interface {
	PoolInterface
	GetDenied(ctx context.Context, class EgressClass) (*Slot, error)
}

var _ DeniedSlotPool = (*Pool)(nil)
