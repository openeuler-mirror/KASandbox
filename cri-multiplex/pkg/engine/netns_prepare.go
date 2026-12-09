package engine

import (
	"errors"
	"fmt"
	"net"
	"os"
	goruntime "runtime"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// Network layout the orchestrator uses inside an external (CNI) netns, see
// packages/orchestrator/internal/sandbox/network/slot.go: the guest tap, the
// Android mobile tap and their netns-side addresses.
const (
	sandboxTapName      = "tap0"
	sandboxTapCIDR      = "169.254.0.22/30"
	sandboxExtraTapName = "cvd-mtap"
	sandboxExtraTapCIDR = "192.168.97.1/30"
)

// sandboxNetNSSysctls are set in a prepared netns: forwarding between the pod
// interface and the taps, and quick ARP retries on tap0. The first ARP request
// to the guest can be dropped while the tap queue is still being activated,
// and the kernel default retries only after one second.
var sandboxNetNSSysctls = []struct{ path, value string }{
	{"/proc/sys/net/ipv4/ip_forward", "1"},
	{"/proc/sys/net/ipv4/neigh/" + sandboxTapName + "/retrans_time_ms", "10"},
	{"/proc/sys/net/ipv4/neigh/" + sandboxTapName + "/mcast_solicit", "190"},
	{"/proc/sys/net/ipv4/neigh/" + sandboxTapName + "/ucast_solicit", "190"},
}

// prepareSandboxNetNS does, ahead of sandbox creation, the per-netns setup the
// orchestrator would otherwise do on the creation path: lo up, the default
// route via the CNI gateway, both taps addressed and up, and the sysctls above. Every
// device step takes the host-wide rtnl lock, and a creation burst that did them
// for each sandbox queued on it. The orchestrator finds the taps up and skips
// these steps.
func prepareSandboxNetNS(netnsPath, gateway string) error {
	errCh := make(chan error, 1)
	go func() {
		goruntime.LockOSThread()
		restored, err := prepareInNetNS(netnsPath, gateway)
		// A thread that could not get back to the host netns ends with this
		// goroutine instead of returning to the scheduler.
		if restored {
			goruntime.UnlockOSThread()
		}
		errCh <- err
	}()

	return <-errCh
}

// prepareInNetNS runs on a locked thread; restored reports whether the thread
// is back in the host netns.
func prepareInNetNS(netnsPath, gateway string) (restored bool, err error) {
	hostNS, err := netns.Get()
	if err != nil {
		return true, fmt.Errorf("get host netns: %w", err)
	}
	defer hostNS.Close()

	target, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return true, fmt.Errorf("open netns %s: %w", netnsPath, err)
	}
	defer target.Close()

	if err = netns.Set(target); err != nil {
		return true, fmt.Errorf("enter netns %s: %w", netnsPath, err)
	}
	defer func() {
		if setErr := netns.Set(hostNS); setErr != nil {
			restored = false
			err = errors.Join(err, fmt.Errorf("restore host netns: %w", setErr))
		}
	}()

	// The orchestrator brings lo up in every netns it sets up itself, and CNI
	// configs without the loopback plugin leave it down.
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return true, fmt.Errorf("find lo: %w", err)
	}
	if err = netlink.LinkSetUp(lo); err != nil {
		return true, fmt.Errorf("set lo up: %w", err)
	}
	if gw := net.ParseIP(gateway); gw != nil {
		if err = netlink.RouteAdd(&netlink.Route{Scope: netlink.SCOPE_UNIVERSE, Gw: gw}); err != nil && !errors.Is(err, syscall.EEXIST) {
			return true, fmt.Errorf("add default route via %s: %w", gw, err)
		}
	}
	if err = addSandboxTap(sandboxTapName, sandboxTapCIDR, false); err != nil {
		return true, err
	}
	if err = addSandboxTap(sandboxExtraTapName, sandboxExtraTapCIDR, true); err != nil {
		return true, err
	}
	for _, s := range sandboxNetNSSysctls {
		if err = os.WriteFile(s.path, []byte(s.value), 0o644); err != nil {
			return true, fmt.Errorf("write %s: %w", s.path, err)
		}
	}

	return true, nil
}

// addSandboxTap creates a persistent TAP device the way the orchestrator does
// (IFF_VNET_HDR for the mobile tap, retried without it if the kernel refuses
// the flag), adds the address and brings it up.
func addSandboxTap(name, cidr string, vnetHdr bool) error {
	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		return fmt.Errorf("parse %s address %s: %w", name, cidr, err)
	}

	// A tap or address that already exists comes from an earlier prepare of the
	// same netns, so preparing it again succeeds. TUNSETIFF on the name of an
	// existing persistent tap fails with EBUSY, so look the tap up first.
	link, err := netlink.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("find tap %s: %w", name, err)
		}
		err = linkAddSandboxTap(name, vnetHdr)
		if err != nil && vnetHdr {
			err = linkAddSandboxTap(name, false)
		}
		if err != nil {
			return fmt.Errorf("create tap %s: %w", name, err)
		}
		if link, err = netlink.LinkByName(name); err != nil {
			return fmt.Errorf("find tap %s: %w", name, err)
		}
	}
	if err = netlink.AddrAdd(link, addr); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("add address to tap %s: %w", name, err)
	}
	if err = netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("set tap %s up: %w", name, err)
	}

	return nil
}

func linkAddSandboxTap(name string, vnetHdr bool) error {
	attrs := netlink.NewLinkAttrs()
	attrs.Name = name
	tap := &netlink.Tuntap{Mode: netlink.TUNTAP_MODE_TAP, LinkAttrs: attrs}
	if vnetHdr {
		tap.Flags = netlink.TUNTAP_VNET_HDR
	}

	// Keep the temporary tun fd out of CNI plugin processes forked meanwhile.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	return netlink.LinkAdd(tap)
}
