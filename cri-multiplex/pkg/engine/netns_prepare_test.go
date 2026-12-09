package engine

import (
	"errors"
	"fmt"
	"net"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// TestPrepareSandboxNetNS prepares a throwaway named netns twice and checks lo,
// the taps, the default route and the sysctls inside it.
func TestPrepareSandboxNetNS(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()

	host, err := netns.Get()
	if err != nil {
		t.Fatalf("get host netns: %v", err)
	}
	defer host.Close()

	name := fmt.Sprintf("e2b-preptest-%d", os.Getpid())
	ns, err := netns.NewNamed(name)
	if errors.Is(err, os.ErrPermission) {
		t.Skipf("cannot create a netns here: %v", err)
	}
	if err != nil {
		t.Fatalf("new netns: %v", err)
	}
	defer func() {
		_ = netns.Set(host)
		ns.Close()
		_ = netns.DeleteNamed(name)
	}()

	// pod interface in the gateway's subnet, as CNI leaves it
	if err = netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}}); err != nil {
		t.Fatalf("add eth0: %v", err)
	}
	eth0, err := netlink.LinkByName("eth0")
	if err != nil {
		t.Fatalf("find eth0: %v", err)
	}
	podAddr, _ := netlink.ParseAddr("10.98.0.2/24")
	if err = netlink.AddrAdd(eth0, podAddr); err != nil {
		t.Fatalf("address eth0: %v", err)
	}
	if err = netlink.LinkSetUp(eth0); err != nil {
		t.Fatalf("eth0 up: %v", err)
	}
	if err = netns.Set(host); err != nil {
		t.Fatalf("back to host netns: %v", err)
	}

	// The handle's fd path does not depend on where netns mounts named netns.
	// A second prepare of the same netns (a retry after a partial prepare)
	// succeeds too.
	nsPath := "/proc/self/fd/" + strconv.Itoa(int(ns))
	for run := 1; run <= 2; run++ {
		if err = prepareSandboxNetNS(nsPath, "10.98.0.1"); err != nil {
			t.Fatalf("prepareSandboxNetNS (run %d): %v", run, err)
		}
	}

	if err = netns.Set(ns); err != nil {
		t.Fatalf("enter netns: %v", err)
	}
	if lo, err := netlink.LinkByName("lo"); err != nil || lo.Attrs().Flags&net.FlagUp == 0 {
		t.Errorf("lo is not up (%v)", err)
	}
	for _, tap := range []struct{ name, cidr string }{
		{sandboxTapName, sandboxTapCIDR},
		{sandboxExtraTapName, sandboxExtraTapCIDR},
	} {
		link, err := netlink.LinkByName(tap.name)
		if err != nil {
			t.Fatalf("find %s: %v", tap.name, err)
		}
		if link.Type() != "tuntap" || link.Attrs().Flags&net.FlagUp == 0 {
			t.Errorf("%s: type %s flags %v, want an up tuntap", tap.name, link.Type(), link.Attrs().Flags)
		}
		addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil || len(addrs) != 1 || addrs[0].IPNet.String() != tap.cidr {
			t.Errorf("%s addresses %v (%v), want %s", tap.name, addrs, err, tap.cidr)
		}
	}

	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		t.Fatalf("list routes: %v", err)
	}
	var defaultVia string
	for _, r := range routes {
		if r.Gw == nil {
			continue
		}
		// netlink reports the default route with a nil or a 0.0.0.0/0 Dst
		if r.Dst == nil {
			defaultVia = r.Gw.String()
		} else if ones, _ := r.Dst.Mask.Size(); ones == 0 {
			defaultVia = r.Gw.String()
		}
	}
	if defaultVia != "10.98.0.1" {
		t.Errorf("default route via %q, want 10.98.0.1", defaultVia)
	}

	for _, s := range sandboxNetNSSysctls {
		b, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatalf("read %s: %v", s.path, err)
		}
		got := strings.TrimSpace(string(b))
		if strings.HasSuffix(s.path, "retrans_time_ms") {
			// stored in jiffies, read back rounded up
			if v, _ := strconv.Atoi(got); v < 10 || v > 20 {
				t.Errorf("%s = %s, want about %s", s.path, got, s.value)
			}
			continue
		}
		if got != s.value {
			t.Errorf("%s = %s, want %s", s.path, got, s.value)
		}
	}
}
