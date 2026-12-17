package nbd

import (
	"fmt"
	"sync"

	"github.com/mdlayher/genetlink"
)

var netlinkAccess struct {
	once sync.Once
	err  error
}

// CheckNetlinkAccess resolves the "nbd" generic-netlink family from the
// current network namespace.
//
// The NBD device is node-global, but the generic-netlink control plane is
// subject to the per-family netnsok flag: when the kernel's nbd genl family
// does not set netnsok (or a downstream kernel dropped it), genl_family_rcv_msg
// rejects requests from a non-init network namespace with -ENOENT. The agentpod
// shape runs the orchestrator inside the Pod network namespace, so this check
// turns a confusing first-Connect ENOENT into a clear startup error.
func CheckNetlinkAccess() error {
	netlinkAccess.once.Do(func() {
		conn, err := genetlink.Dial(nil)
		if err != nil {
			netlinkAccess.err = fmt.Errorf("dial generic netlink: %w", err)
			return
		}
		defer conn.Close()

		if _, err := conn.GetFamily("nbd"); err != nil {
			netlinkAccess.err = fmt.Errorf(
				"nbd generic-netlink family is not usable from this network namespace (kernel nbd genl family needs netnsok=1): %w", err)
		}
	})

	return netlinkAccess.err
}
