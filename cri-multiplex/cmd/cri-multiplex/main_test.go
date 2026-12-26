package main

import (
	"net"
	"testing"
)

func up(name string, ips ...string) nodeIface {
	parsed := make([]net.IP, 0, len(ips))
	for _, s := range ips {
		parsed = append(parsed, net.ParseIP(s))
	}
	return nodeIface{Name: name, Flags: net.FlagUp, IPs: parsed}
}

func TestSelectNodeIPSkipsCubeLinkLocalAndVirtualNICs(t *testing.T) {
	lo := up("lo", "127.0.0.1")
	lo.Flags |= net.FlagLoopback
	got := selectNodeIP([]nodeIface{
		lo,
		up("cube-dns0", "169.254.254.53"),
		up("cube-dev", "192.168.0.1"),
		up("veth0", "10.1.1.1"),
		{Name: "eth1", Flags: 0, IPs: []net.IP{net.ParseIP("10.9.9.9")}},
		up("eth0", "169.254.1.1", "10.0.0.8"),
	})
	if got != "10.0.0.8" {
		t.Fatalf("selected %q", got)
	}
}

func TestSelectNodeIPEmptyWhenOnlyCubeOrLinkLocal(t *testing.T) {
	got := selectNodeIP([]nodeIface{
		up("cube-dns0", "169.254.254.53"),
		up("eth0", "169.254.10.10"),
	})
	if got != "" {
		t.Fatalf("selected %q", got)
	}
}

func TestSelectNodeIPKeepsFirstEligible(t *testing.T) {
	got := selectNodeIP([]nodeIface{
		up("eth0", "10.1.0.2"),
		up("eth1", "10.1.0.3"),
	})
	if got != "10.1.0.2" {
		t.Fatalf("selected %q", got)
	}
}

func TestStatePersistenceEnabled(t *testing.T) {
	cases := []struct {
		criType string
		want    bool
	}{
		{criType: "", want: true},
		{criType: "systemd", want: true},
		{criType: "agentpod", want: false},
		{criType: " AgentPod ", want: false},
		{criType: "unknown", want: true},
	}
	for _, tc := range cases {
		if got := statePersistenceEnabled(tc.criType); got != tc.want {
			t.Errorf("statePersistenceEnabled(%q) = %t, want %t", tc.criType, got, tc.want)
		}
	}
}
