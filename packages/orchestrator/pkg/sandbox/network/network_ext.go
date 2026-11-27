//go:build linux

package network

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/vishvananda/netlink"
	"go.uber.org/zap"
)

var slotDisableIPv6 = os.Getenv("E2B_SLOT_DISABLE_IPV6") == "1"

// disableIPv6 turns IPv6 off on the given interfaces of the network namespace
// the calling thread is in ("all" and "default" cover the whole namespace).
// Sandbox networking is IPv4 only. With IPv6 on, every slot interface gets a
// link-local address and neighbour entries, and attaching a tap scans the whole,
// host-wide neighbour table while holding the rtnl lock.
// Only with E2B_SLOT_DISABLE_IPV6=1; by default IPv6 stays on.
func disableIPv6(ifaces ...string) error {
	if !slotDisableIPv6 {
		return nil
	}
	for _, iface := range ifaces {
		err := os.WriteFile(filepath.Join("/proc/sys/net/ipv6/conf", iface, "disable_ipv6"), []byte("1"), 0o644)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	return nil
}

// E2B_VETH_SINGLE_QUEUE=1 creates the veth with one TX and one RX queue on each
// end. Without it the kernel gives each end a queue per CPU (384 on Kunpeng 950)
// and shrinks them back to 1 after registration; shrinking the queues runs a
// synchronize_net under rtnl, that is, one RCU expedited grace period, which
// every slot waits for when slots are refilled and the pool is populated.
var vethSingleQueue = os.Getenv("E2B_VETH_SINGLE_QUEUE") == "1"

// warnOnError logs err, if any, as a warning. disableIPv6 (E2B_SLOT_DISABLE_IPV6)
// runs before the devices are created, as they inherit "default", and again on
// the host veth, which is re-initialised with the host defaults when it moves.
func warnOnError(ctx context.Context, err error, msg string, fields ...zap.Field) {
	if err != nil {
		logger.L().Warn(ctx, msg, append(fields, zap.Error(err))...)
	}
}

// singleQueueVeth gives the slot veth one queue each way (E2B_VETH_SINGLE_QUEUE).
func singleQueueVeth(attrs *netlink.LinkAttrs) {
	if vethSingleQueue {
		attrs.NumTxQueues = 1
		attrs.NumRxQueues = 1
	}
}
