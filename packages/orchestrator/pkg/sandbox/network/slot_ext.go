//go:build linux

package network

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/containernetworking/plugins/pkg/ns"
)

// EgressDenied reports whether the slot still has the DenyEgress chain. Only
// a slot from the pool's deny-egress queue (E2B_HARVEST_DENIED_SLOTS) is
// handed out that way; every other slot is reset before reuse.
func (s *Slot) EgressDenied() bool {
	return s.egressDenied.Load()
}

// slotExt holds the Slot fields this tree adds.
type slotExt struct {
	// egressDenied is set while the last committed chain is the DenyEgress
	// one, so recycle can keep the slot for the next throwaway
	// (E2B_HARVEST_DENIED_SLOTS).
	egressDenied atomic.Bool

	// tap is the TAP queue the tap keeper holds for this slot (E2B_TAP_HOLD,
	// see tap_keeper.go).
	tap heldTap
}

// closeFirewallInNamespace closes the firewall for CloseFirewall. A lasting
// socket is bound to the slot namespace since it was opened, so the table
// delete needs no namespace switch; Close closes the socket even when the
// delete fails, and the firewall is dropped then too: a namespace that cannot
// be entered must not keep the socket open, or it leaks and pins that
// namespace. A per-operation socket, or the transient one a failed reset of the
// lasting socket falls back to, is opened in the calling thread's namespace, so
// the table delete runs inside the slot namespace. A namespace that is already
// gone took the table with it.
func (s *Slot) closeFirewallInNamespace() error {
	if s.Firewall.inSlotNamespace() {
		err := s.Firewall.Close()
		if err != nil {
			s.Firewall = nil
		}

		return err
	}

	n, err := ns.GetNS(s.NamespacePath())
	if err != nil {
		var notExist ns.NSPathNotExistErr
		if errors.As(err, &notExist) {
			closeErr := s.Firewall.closeConn()
			s.Firewall = nil
			if closeErr != nil {
				return fmt.Errorf("conn: %w", closeErr)
			}

			return nil
		}

		return fmt.Errorf("failed to get slot network namespace '%s': %w", s.NamespaceID(), err)
	}
	defer n.Close()

	return n.Do(func(_ ns.NetNS) error { return s.Firewall.Close() })
}
