package network

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/coreos/go-iptables/iptables"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

// TestDropTokenRulesFromTable 是批量删除的回归测试：iptables-save -c 的规则行
// 以 "[pkts:bytes] " 计数器开头，曾导致 HasPrefix(line, "-A ") 判定恒假、
// 删除静默失效（每次重启/压测泄漏整代规则，表膨胀到 2 万条）。
// 用 mangle 表测试：orchestrator 只写 nat/filter，整表 restore 不会与运行中
// 的槽位创建竞争；计数器前缀格式各表一致。
func TestDropTokenRulesFromTable(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	tables, err := iptables.New()
	if err != nil {
		t.Skipf("iptables unavailable: %v", err)
	}

	const (
		table = "mangle"
		chain = "E2B-DROP-TEST"
		token = "veth-t0k99"
	)

	if err := tables.NewChain(table, chain); err != nil {
		t.Fatalf("NewChain: %v", err)
	}

	defer func() {
		if err := tables.ClearAndDeleteChain(table, chain); err != nil {
			t.Errorf("cleanup chain: %v", err)
		}
	}()

	// 一条带 token、一条不带；不带 token 的规则必须原样保留
	if err := tables.Append(table, chain, "-i", token, "-j", "RETURN"); err != nil {
		t.Fatalf("Append token rule: %v", err)
	}

	if err := tables.Append(table, chain, "-j", "RETURN"); err != nil {
		t.Fatalf("Append plain rule: %v", err)
	}

	if err := dropTokenRulesFromTable(table, map[string]struct{}{token: {}}); err != nil {
		t.Fatalf("dropTokenRulesFromTable: %v", err)
	}

	rules, err := tables.List(table, chain)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var tokenLeft, plainLeft int

	for _, r := range rules {
		if strings.Contains(r, token) {
			tokenLeft++
		}

		if r == "-A "+chain+" -j RETURN" {
			plainLeft++
		}
	}

	if tokenLeft != 0 {
		t.Fatalf("token rule not removed, remaining rules: %v", rules)
	}

	if plainLeft != 1 {
		t.Fatalf("plain rule should be kept exactly once, got %d in %v", plainLeft, rules)
	}
}

func TestApplyExternalNetNSRulesNftPreconditions(t *testing.T) {
	t.Parallel()

	slot, err := NewExternalNetNSSlot("v4", &orchestrator.SandboxRuntimeNetworkConfig{
		Mode:      orchestrator.SandboxRuntimeNetworkConfig_CNI_EXTERNAL_NETNS,
		NetnsPath: "/var/run/netns/e2b-v4",
		PodIp:     "10.233.71.159",
	}, Config{})
	require.NoError(t, err)
	require.ErrorContains(t, slot.applyExternalNetNSRulesNft(), "not initialized")
	assert.False(t, slot.extNetNSRulesNft)

	v6, err := NewExternalNetNSSlot("v6", &orchestrator.SandboxRuntimeNetworkConfig{
		Mode:      orchestrator.SandboxRuntimeNetworkConfig_CNI_EXTERNAL_NETNS,
		NetnsPath: "/var/run/netns/e2b-v6",
		PodIp:     "fd00::5",
	}, Config{})
	require.NoError(t, err)
	v6.Firewall = &Firewall{}
	require.ErrorContains(t, v6.applyExternalNetNSRulesNft(), "IPv4")
	assert.False(t, v6.extNetNSRulesNft)

	m := ifnameMatch(expr.MetaKeyOIFNAME, "eth0")
	require.Len(t, m, 2)
	cmp, ok := m[1].(*expr.Cmp)
	require.True(t, ok)
	assert.Equal(t, append([]byte("eth0"), make([]byte, 12)...), cmp.Data)
}

// TestExternalNetNSRulesNft installs and removes the external netns rules in a
// throwaway network namespace and reads them back from the kernel.
func TestExternalNetNSRulesNft(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origin, err := netns.Get()
	require.NoError(t, err)
	defer origin.Close()

	testNS := newTestNetNS(t)
	defer func() {
		require.NoError(t, netns.Set(origin))
		testNS.Close()
	}()

	slot, err := NewExternalNetNSSlot("nft", &orchestrator.SandboxRuntimeNetworkConfig{
		Mode:      orchestrator.SandboxRuntimeNetworkConfig_CNI_EXTERNAL_NETNS,
		NetnsPath: "/var/run/netns/e2b-nft",
		IfName:    "eth0",
		PodIp:     "10.233.71.159",
	}, Config{OrchestratorInSandboxIPAddress: "192.0.2.1"})
	require.NoError(t, err)
	require.NoError(t, slot.InitializeFirewall())
	defer func() { require.NoError(t, slot.CloseFirewall()) }()

	require.NoError(t, slot.applyExternalNetNSRulesNft())
	assert.True(t, slot.extNetNSRulesNft)

	conn, err := nftables.New()
	require.NoError(t, err)
	table := &nftables.Table{Name: externalNetNSNftTable, Family: nftables.TableFamilyIPv4}
	rules := func(chain string) []*nftables.Rule {
		r, err := conn.GetRules(table, &nftables.Chain{Name: chain, Table: table})
		require.NoError(t, err)

		return r
	}

	pre := rules("prerouting")
	require.Len(t, pre, 1)
	assert.Len(t, rules("postrouting"), 2)
	assert.Len(t, rules("forward"), 4)

	var dnat *expr.NAT
	var to []byte
	for _, e := range pre[0].Exprs {
		switch v := e.(type) {
		case *expr.NAT:
			dnat = v
		case *expr.Immediate:
			to = v.Data
		}
	}
	require.NotNil(t, dnat)
	assert.Equal(t, expr.NATTypeDestNAT, dnat.Type)
	assert.Equal(t, []byte{169, 254, 0, 21}, to)

	require.NoError(t, slot.removeExternalNetNSRulesNft())
	assert.False(t, slot.extNetNSRulesNft)
	tables, err := conn.ListTablesOfFamily(nftables.TableFamilyIPv4)
	require.NoError(t, err)
	for _, tb := range tables {
		assert.NotEqual(t, externalNetNSNftTable, tb.Name)
	}
}

// newTestNetNS moves the locked thread into a new network namespace. Root in a
// container without CAP_SYS_ADMIN cannot create one, so the test is skipped.
func newTestNetNS(t *testing.T) netns.NsHandle {
	t.Helper()

	ns, err := netns.New()
	if errors.Is(err, os.ErrPermission) {
		t.Skipf("cannot create a network namespace here: %v", err)
	}
	require.NoError(t, err)

	return ns
}

// TestExternalNetNSRulesForwardDrop covers a netns whose iptables FORWARD
// chain has a DROP policy: an accept in the slot's own forward base chain would
// not let the packets through, so the forward accepts go into that FORWARD
// chain, the NAT rules stay in nftables, and removing the network deletes both.
func TestExternalNetNSRulesForwardDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origin, err := netns.Get()
	require.NoError(t, err)
	defer origin.Close()

	testNS := newTestNetNS(t)
	defer func() {
		require.NoError(t, netns.Set(origin))
		testNS.Close()
	}()

	tables, err := iptables.New()
	if err != nil {
		t.Skipf("iptables unavailable: %v", err)
	}
	require.NoError(t, tables.ChangePolicy("filter", "FORWARD", "DROP"))

	slot, err := NewExternalNetNSSlot("fwd", &orchestrator.SandboxRuntimeNetworkConfig{
		Mode:      orchestrator.SandboxRuntimeNetworkConfig_CNI_EXTERNAL_NETNS,
		NetnsPath: "/proc/thread-self/ns/net",
		IfName:    "eth0",
		PodIp:     "10.233.71.161",
	}, Config{OrchestratorInSandboxIPAddress: "192.0.2.1"})
	require.NoError(t, err)
	require.NoError(t, slot.InitializeFirewall())

	require.NoError(t, slot.applyExternalNetNSRulesNft())
	assert.True(t, slot.extNetNSRulesNft)
	assert.True(t, slot.extNetNSForwardIptables)

	conn, err := nftables.New()
	require.NoError(t, err)
	chains, err := conn.ListChainsOfTableFamily(nftables.TableFamilyIPv4)
	require.NoError(t, err)
	var natChains []string
	for _, c := range chains {
		if c.Table.Name == externalNetNSNftTable {
			natChains = append(natChains, c.Name)
		}
	}
	assert.ElementsMatch(t, []string{"prerouting", "postrouting"}, natChains)

	accepts := func() []string {
		rules, err := tables.List("filter", "FORWARD")
		require.NoError(t, err)
		var out []string
		for _, r := range rules {
			if strings.HasSuffix(r, "-j ACCEPT") {
				out = append(out, r)
			}
		}

		return out
	}
	var want []string
	for _, p := range slot.externalNetNSForwardPairs() {
		want = append(want, fmt.Sprintf("-A FORWARD -i %s -o %s -j ACCEPT", p[0], p[1]))
	}
	assert.ElementsMatch(t, want, accepts())

	// No taps were created here; only the rules are removed.
	slot.extNetNSPrepared = true
	require.NoError(t, slot.RemoveExternalNetNSNetwork())
	assert.False(t, slot.extNetNSForwardIptables)
	assert.Empty(t, accepts())
	nftTables, err := conn.ListTablesOfFamily(nftables.TableFamilyIPv4)
	require.NoError(t, err)
	for _, tb := range nftTables {
		assert.NotEqual(t, externalNetNSNftTable, tb.Name)
	}
}

// TestExternalNetNSPrepared checks the detection of a netns prepared by the
// CRI netns pool in a throwaway network namespace.
func TestExternalNetNSPrepared(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origin, err := netns.Get()
	require.NoError(t, err)
	defer origin.Close()

	testNS := newTestNetNS(t)
	defer func() {
		require.NoError(t, netns.Set(origin))
		testNS.Close()
	}()

	slot, err := NewExternalNetNSSlot("prep", &orchestrator.SandboxRuntimeNetworkConfig{
		Mode:      orchestrator.SandboxRuntimeNetworkConfig_CNI_EXTERNAL_NETNS,
		NetnsPath: "/var/run/netns/e2b-prep",
		PodIp:     "10.233.71.160",
	}, Config{})
	require.NoError(t, err)
	assert.False(t, slot.externalNetNSPrepared(), "empty netns")

	require.NoError(t, createTap(tapOpts{Name: slot.TapName(), Address: &net.IPNet{IP: slot.TapIP(), Mask: slot.TapCIDR()}}))
	assert.False(t, slot.externalNetNSPrepared(), "only tap0")

	require.NoError(t, createTap(tapOpts{Name: slot.ExtraTapName(), Address: &net.IPNet{IP: slot.ExtraTapIP(), Mask: slot.ExtraTapCIDR()}, VnetHdr: true}))
	assert.True(t, slot.externalNetNSPrepared(), "both taps up")

	extra, err := netlink.LinkByName(slot.ExtraTapName())
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetDown(extra))
	assert.False(t, slot.externalNetNSPrepared(), "extra tap down")
}
