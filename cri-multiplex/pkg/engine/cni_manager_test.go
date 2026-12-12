package engine

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestLoadDefaultNetworkConfPrefersConflist(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "20-conf.conf"), `{"cniVersion":"1.0.0","name":"conf-net","type":"bridge"}`)
	writeFile(t, filepath.Join(dir, "10-list.conflist"), `{"cniVersion":"1.0.0","name":"list-net","plugins":[{"type":"bridge"}]}`)

	conf, err := loadDefaultNetworkConf(dir)
	if err != nil {
		t.Fatalf("loadDefaultNetworkConf: %v", err)
	}
	if conf.Name != "list-net" {
		t.Fatalf("selected network = %q, want list-net", conf.Name)
	}
}

func TestLoadDefaultNetworkConfFallsBackToConf(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "20-b.conf"), `{"cniVersion":"1.0.0","name":"b-net","type":"bridge"}`)
	writeFile(t, filepath.Join(dir, "10-a.conf"), `{"cniVersion":"1.0.0","name":"a-net","type":"bridge"}`)

	conf, err := loadDefaultNetworkConf(dir)
	if err != nil {
		t.Fatalf("loadDefaultNetworkConf: %v", err)
	}
	if conf.Name != "a-net" {
		t.Fatalf("selected network = %q, want a-net", conf.Name)
	}
}

func TestLoadDefaultNetworkConfNoConfigs(t *testing.T) {
	if _, err := loadDefaultNetworkConf(t.TempDir()); err == nil {
		t.Fatal("expected no configs error")
	}
}

func TestCNIRuntimeConfArgs(t *testing.T) {
	m := &CNIManager{ifName: "eth9"}
	cfg := &runtime.PodSandboxConfig{Metadata: &runtime.PodSandboxMetadata{
		Name:      "pod-a",
		Namespace: "ns-a",
		Uid:       "uid-a",
	}}

	rt := m.runtimeConf("sandbox-a", "/var/run/netns/test", cfg)
	if rt.ContainerID != "sandbox-a" || rt.NetNS != "/var/run/netns/test" || rt.IfName != "eth9" {
		t.Fatalf("runtime conf basic fields mismatch: %+v", rt)
	}

	got := map[string]string{}
	for _, arg := range rt.Args {
		got[arg[0]] = arg[1]
	}
	want := map[string]string{
		"IgnoreUnknown":              "1",
		"K8S_POD_NAMESPACE":          "ns-a",
		"K8S_POD_NAME":               "pod-a",
		"K8S_POD_INFRA_CONTAINER_ID": "sandbox-a",
		"K8S_POD_UID":                "uid-a",
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("arg %s = %q, want %q; args=%v", k, got[k], v, rt.Args)
		}
	}
}

func TestFirstIPv4AndShortID(t *testing.T) {
	ipv6 := net.IPNet{IP: net.ParseIP("fd00::1"), Mask: net.CIDRMask(64, 128)}
	ipv4 := net.IPNet{IP: net.ParseIP("10.0.0.12"), Mask: net.CIDRMask(24, 32)}
	result := &current.Result{IPs: []*current.IPConfig{
		{Address: ipv6},
		{Address: ipv4, Gateway: net.ParseIP("10.0.0.1")},
	}}

	ip, gw := firstIPv4(result)
	if ip != "10.0.0.12" || gw != "10.0.0.1" {
		t.Fatalf("firstIPv4 = (%q, %q), want (10.0.0.12, 10.0.0.1)", ip, gw)
	}

	noIPv4 := &current.Result{IPs: []*current.IPConfig{{Address: ipv6}}}
	ip, gw = firstIPv4(noIPv4)
	if ip != "" || gw != "" {
		t.Fatalf("firstIPv4 with no IPv4 = (%q, %q), want empty", ip, gw)
	}

	// 超长 ID：前 6 字符 + sha256 前 6 位 hex，保证同前缀批量 ID 不碰撞
	if got := shortID("  abcdefghijklmnopqrstuvwxyz "); got != "abcdef71c480" {
		t.Fatalf("shortID = %q, want abcdef71c480", got)
	}

	// 回归：批量创建时 UID 共享前缀（e2bbulk-direct-100-...），短 ID 必须不同
	a := shortID("e2bbulk-direct-100-1178721552619941")
	b := shortID("e2bbulk-direct-100-2178721552620000")
	if a == b {
		t.Fatalf("shortID collision for shared-prefix ids: %q", a)
	}
	if len(a) != 12 || len(b) != 12 {
		t.Fatalf("shortID length = (%d, %d), want 12", len(a), len(b))
	}

	// 短 ID 原样返回
	if got := shortID("short-id"); got != "short-id" {
		t.Fatalf("shortID = %q, want short-id", got)
	}
}

func TestNewCNIManagerDefaults(t *testing.T) {
	confDir := t.TempDir()
	binDir := t.TempDir()
	writeFile(t, filepath.Join(confDir, "10-test.conflist"), `{"cniVersion":"1.0.0","name":"test-net","plugins":[{"type":"bridge"}]}`)

	m, err := NewCNIManager(CNIConfig{ConfDir: confDir, BinDir: binDir})
	if err != nil {
		t.Fatalf("NewCNIManager: %v", err)
	}
	if m.ifName != "eth0" || m.netNSDir != "/var/run/netns" || m.prefix != "e2b-" {
		t.Fatalf("defaults mismatch: ifName=%q netNSDir=%q prefix=%q", m.ifName, m.netNSDir, m.prefix)
	}
}

var _ = cnitypes.Result(&current.Result{})

func TestNewCNIManagerDelConfig(t *testing.T) {
	confDir := t.TempDir()
	binDir := t.TempDir()
	writeFile(t, filepath.Join(confDir, "10-test.conflist"), `{"cniVersion":"1.0.0","name":"test-net","plugins":[{"type":"bridge"}]}`)

	// 默认：detached 超时取 cniDelDetachedTimeout，并发上限取 cniDelMaxConcurrency。
	m, err := NewCNIManager(CNIConfig{ConfDir: confDir, BinDir: binDir})
	if err != nil {
		t.Fatalf("NewCNIManager: %v", err)
	}
	if m.delTimeout != cniDelDetachedTimeout {
		t.Fatalf("default delTimeout = %v, want %v", m.delTimeout, cniDelDetachedTimeout)
	}
	if cap(m.delSem) != cniDelMaxConcurrency {
		t.Fatalf("default delSem capacity = %d, want %d", cap(m.delSem), cniDelMaxConcurrency)
	}

	// 显式配置生效。
	m2, err := NewCNIManager(CNIConfig{ConfDir: confDir, BinDir: binDir, DelTimeout: 5 * time.Second, DelConcurrency: 3})
	if err != nil {
		t.Fatalf("NewCNIManager: %v", err)
	}
	if m2.delTimeout != 5*time.Second || cap(m2.delSem) != 3 {
		t.Fatalf("configured delTimeout/delSem mismatch: %v/%d", m2.delTimeout, cap(m2.delSem))
	}

	// 负值 = 显式不限制并发。
	m3, err := NewCNIManager(CNIConfig{ConfDir: confDir, BinDir: binDir, DelConcurrency: -1})
	if err != nil {
		t.Fatalf("NewCNIManager: %v", err)
	}
	if m3.delSem != nil {
		t.Fatalf("DelConcurrency<0 should disable the semaphore, got %v", m3.delSem)
	}
}

func TestDelTimeoutOrDefault(t *testing.T) {
	if got := (&CNIManager{}).delTimeoutOrDefault(); got != cniDelDetachedTimeout {
		t.Fatalf("zero delTimeout = %v, want default %v", got, cniDelDetachedTimeout)
	}
	if got := (&CNIManager{delTimeout: time.Minute}).delTimeoutOrDefault(); got != time.Minute {
		t.Fatalf("delTimeout = %v, want 1m", got)
	}
}

func TestAcquireDelSlotLimitsConcurrency(t *testing.T) {
	m := &CNIManager{delSem: make(chan struct{}, 1)}
	release, err := m.acquireDelSlot(context.Background())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	// 槽位被占用时第二个 acquire 在 ctx 窗口内拿不到 → 超时失败。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := m.acquireDelSlot(ctx); err == nil {
		t.Fatal("expected second acquire to time out while the slot is held")
	}

	release()
	release2, err := m.acquireDelSlot(context.Background())
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	release2()
}

func TestAcquireDelSlotUnlimited(t *testing.T) {
	m := &CNIManager{}
	release, err := m.acquireDelSlot(context.Background())
	if err != nil {
		t.Fatalf("nil semaphore acquire: %v", err)
	}
	release()
}

// TestDetachedDelContextIgnoresClientCancel 验证方案 2 的核心语义：客户端 ctx 已取消
// （kubelet/crictl deadline）时，剥离取消信号后生成的 detached ctx 仍可用，并发限流
// 排队照常进行，DEL 不会因为客户端超时而被提前 SIGKILL。
func TestDetachedDelContextIgnoresClientCancel(t *testing.T) {
	m := &CNIManager{delSem: make(chan struct{}, 1)}
	clientCtx, cancel := context.WithCancel(context.Background())
	cancel()

	delCtx, delCancel := context.WithTimeout(context.WithoutCancel(clientCtx), m.delTimeoutOrDefault())
	defer delCancel()
	if err := delCtx.Err(); err != nil {
		t.Fatalf("detached del ctx should not inherit the client cancel: %v", err)
	}
	release, err := m.acquireDelSlot(delCtx)
	if err != nil {
		t.Fatalf("acquire with detached ctx: %v", err)
	}
	release()
}

// TestDelWaitBudgetSeparatedFromExecBudget 固化方案 1 的修正：信号量排队等待用独立
// 的宽松 detached 预算（cniDelWaitTimeout），不能与单次执行预算（cniDelDetachedTimeout）
// 共用——否则 300 并发 × 300 池场景下后到者排队几十秒会把 30s 执行预算耗尽，
// 整批删除因排队超时失败并留下半删残留（实测复现 256/300 失败）。
func TestDelWaitBudgetSeparatedFromExecBudget(t *testing.T) {
	if cniDelWaitTimeout <= cniDelDetachedTimeout {
		t.Fatalf("cniDelWaitTimeout=%v must exceed cniDelDetachedTimeout=%v", cniDelWaitTimeout, cniDelDetachedTimeout)
	}

	// 客户端 ctx 已取消时，排队等待仍走 detached wait 预算（与执行预算无关）。
	m := &CNIManager{delSem: make(chan struct{}, 1)}
	clientCtx, cancel := context.WithCancel(context.Background())
	cancel()

	waitCtx, waitCancel := context.WithTimeout(context.WithoutCancel(clientCtx), cniDelWaitTimeout)
	defer waitCancel()
	release, err := m.acquireDelSlot(waitCtx)
	if err != nil {
		t.Fatalf("acquire with detached wait ctx: %v", err)
	}
	release()
}
