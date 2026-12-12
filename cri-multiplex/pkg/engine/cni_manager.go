package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"time"

	"github.com/containernetworking/cni/libcni"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/vishvananda/netns"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type CNIManager struct {
	confDir  string
	binDir   string
	ifName   string
	netNSDir string
	prefix   string

	cniConfig *libcni.CNIConfig
	netConfig *libcni.NetworkConfigList

	// delSem 限制并发 CNI DEL（见 cniDelMaxConcurrency）；nil 表示不限制。
	delSem chan struct{}
	// delTimeout 是单次 CNI DEL 的 detached 超时，见 cniDelDetachedTimeout。
	delTimeout time.Duration
}

type cniNetworkManager interface {
	Add(ctx context.Context, sandboxID string, podCfg *runtime.PodSandboxConfig) (*CNIRecord, error)
	Del(ctx context.Context, rec *CNIRecord, podCfg *runtime.PodSandboxConfig) error
	// NetNSName 返回 sandboxID 对应的 netns 名（与 Add 内部一致），
	// 供调用方在 Add 之前提前标记 pending。
	NetNSName(sandboxID string) string
}

type CNIRecord struct {
	SandboxID  string
	Network    string
	IfName     string
	NetNSName  string
	NetNSPath  string
	PodIP      string
	Gateway    string
	DNS        []string
	ResultJSON []byte

	// 子阶段耗时（毫秒），仅 direct ADD 路径填写，池化命中时全 0。
	NetnsMs  int64 // netns 创建（NewNamed + 切回宿主 ns）
	LoUpMs   int64 // netns 内 lo up（fork ip 命令）
	PluginMs int64 // CNI 插件执行（bridge + host-local）
	ParseMs  int64 // 结果解析
}

// DefaultCNIConfDir is the CNI configuration directory of the dedicated e2b network that the deployment writes
// (k8s-deploy.sh). It is not the node's /etc/cni/net.d: the network there belongs to the cluster CNI, and the stale
// lease release would treat the leases of other pods on it as leaked.
const DefaultCNIConfDir = "/etc/cni/net-e2b.d"

// cniDelDetachedTimeout 是单次 CNI DEL 的独立（detached）超时。CNI DEL 会剥离
// 调用方 ctx 的取消信号，用这个超时约束插件执行：客户端超时（kubelet/crictl
// deadline）只影响调用方返回，不再 SIGKILL bridge 插件、留下半删的 iptables
// 规则/host-local 租约；未完成的部分由 CleanupManager 重试补齐。
const cniDelDetachedTimeout = 30 * time.Second

// cniDelMaxConcurrency 是并发 CNI DEL 上限。bridge 插件每次 DEL 都要抢宿主
// /run/xtables.lock 并扫整张 nat 表（池化后动辄上千条），并发过高会互相拖慢，
// 单次 DEL 被拖过调用方 deadline（历史上观察到 14~25s）。信号量把并发压到
// 可控数量，让单次 DEL 稳定在亚秒级完成。
const cniDelMaxConcurrency = 16

// cniDelWaitTimeout 是并发 DEL 信号量的排队等待预算（同样 detached）。排队
// 等待与插件执行必须分离：大批量并发删除（如 300 并发 × 300 池）时，后到者
// 可能在信号量上等几十秒甚至数分钟，这段等待不能吃掉单次执行的
// cniDelDetachedTimeout（30s）预算——否则整批删除会因排队超时全部失败并留下
// 半删残留。执行预算保证每个槽位最迟 30s 释放，因此 10 分钟的排队预算对任何
// 实际批次都足够（避免无限挂起的兜底）。
const cniDelWaitTimeout = 10 * time.Minute

func NewCNIManager(cfg CNIConfig) (*CNIManager, error) {
	if cfg.ConfDir == "" {
		cfg.ConfDir = DefaultCNIConfDir
	}
	if cfg.BinDir == "" {
		cfg.BinDir = "/opt/cni/bin"
	}
	if cfg.IfName == "" {
		cfg.IfName = "eth0"
	}
	if cfg.NetNSDir == "" {
		cfg.NetNSDir = "/var/run/netns"
	}
	if cfg.NetNSPrefix == "" {
		cfg.NetNSPrefix = "e2b-"
	}

	netConfig, err := loadDefaultNetworkConf(cfg.ConfDir)
	if err != nil {
		return nil, fmt.Errorf("load cni config from %s: %w", cfg.ConfDir, err)
	}

	delTimeout := cfg.DelTimeout
	if delTimeout <= 0 {
		delTimeout = cniDelDetachedTimeout
	}
	var delSem chan struct{}
	if cfg.DelConcurrency > 0 {
		delSem = make(chan struct{}, cfg.DelConcurrency)
	} else if cfg.DelConcurrency == 0 {
		// 0 表示使用默认并发上限；负数表示显式不限制。
		delSem = make(chan struct{}, cniDelMaxConcurrency)
	}

	return &CNIManager{
		confDir:    cfg.ConfDir,
		binDir:     cfg.BinDir,
		ifName:     cfg.IfName,
		netNSDir:   cfg.NetNSDir,
		prefix:     cfg.NetNSPrefix,
		cniConfig:  libcni.NewCNIConfig([]string{cfg.BinDir}, nil),
		netConfig:  netConfig,
		delSem:     delSem,
		delTimeout: delTimeout,
	}, nil
}

func loadDefaultNetworkConf(confDir string) (*libcni.NetworkConfigList, error) {
	files, err := libcni.ConfFiles(confDir, []string{".conflist"})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		files, err = libcni.ConfFiles(confDir, []string{".conf", ".json"})
		if err != nil {
			return nil, err
		}
	}
	if len(files) == 0 {
		return nil, libcni.NoConfigsFoundError{Dir: confDir}
	}
	sort.Strings(files)
	if filepath.Ext(files[0]) == ".conflist" {
		return libcni.ConfListFromFile(files[0])
	}
	conf, err := libcni.ConfFromFile(files[0])
	if err != nil {
		return nil, err
	}
	return libcni.ConfListFromConf(conf)
}

// NetNSName 返回 sandboxID 对应的 netns 名，与 Add 内部使用的命名一致，
// 供调用方在 Add 之前提前标记 pending（防止 orphan reconciler 误删创建中的 netns）。
func (m *CNIManager) NetNSName(sandboxID string) string {
	return m.prefix + shortID(sandboxID)
}

func (m *CNIManager) Add(ctx context.Context, sandboxID string, podCfg *runtime.PodSandboxConfig) (*CNIRecord, error) {
	if podCfg == nil || podCfg.GetMetadata() == nil {
		return nil, fmt.Errorf("pod sandbox metadata is required for cni add")
	}

	netnsName := m.NetNSName(sandboxID)
	netnsPath := filepath.Join(m.netNSDir, netnsName)

	netnsStart := time.Now()
	goruntime.LockOSThread()
	hostNS, err := netns.Get()
	if err != nil {
		goruntime.UnlockOSThread()
		return nil, fmt.Errorf("get host netns: %w", err)
	}
	netNS, err := netns.NewNamed(netnsName)
	if err != nil {
		_ = hostNS.Close()
		goruntime.UnlockOSThread()
		return nil, fmt.Errorf("create cni netns %s: %w", netnsPath, err)
	}
	if err = netns.Set(hostNS); err != nil {
		_ = netNS.Close()
		_ = hostNS.Close()
		goruntime.UnlockOSThread()
		_ = netns.DeleteNamed(netnsName)
		return nil, fmt.Errorf("restore host netns after creating %s: %w", netnsPath, err)
	}
	_ = hostNS.Close()
	goruntime.UnlockOSThread()
	defer netNS.Close()
	netnsMs := time.Since(netnsStart).Milliseconds()

	loUpStart := time.Now()
	if err := ensureNetNSLoopbackUp(netnsName); err != nil {
		_ = netns.DeleteNamed(netnsName)
		return nil, fmt.Errorf("enable loopback for %s: %w", netnsPath, err)
	}
	loUpMs := time.Since(loUpStart).Milliseconds()

	rt := m.runtimeConf(sandboxID, netnsPath, podCfg)
	pluginStart := time.Now()
	res, err := m.cniConfig.AddNetworkList(ctx, m.netConfig, rt)
	pluginMs := time.Since(pluginStart).Milliseconds()
	if err != nil {
		_ = netNS.Close()
		m.rollbackAdd(ctx, rt, netnsName)
		return nil, fmt.Errorf("cni add %s: %w", sandboxID, err)
	}

	parseStart := time.Now()
	result, err := current.GetResult(res)
	if err != nil {
		m.rollbackAdd(ctx, rt, netnsName)
		return nil, fmt.Errorf("convert cni result %s: %w", sandboxID, err)
	}

	podIP, gateway := firstIPv4(result)
	if podIP == "" {
		m.rollbackAdd(ctx, rt, netnsName)
		return nil, fmt.Errorf("cni add %s did not return an IPv4 address", sandboxID)
	}

	resultJSON, _ := json.Marshal(result)
	parseMs := time.Since(parseStart).Milliseconds()
	return &CNIRecord{
		SandboxID:  sandboxID,
		Network:    m.netConfig.Name,
		IfName:     m.ifName,
		NetNSName:  netnsName,
		NetNSPath:  netnsPath,
		PodIP:      podIP,
		Gateway:    gateway,
		DNS:        append([]string(nil), result.DNS.Nameservers...),
		ResultJSON: resultJSON,
		NetnsMs:    netnsMs,
		LoUpMs:     loUpMs,
		PluginMs:   pluginMs,
		ParseMs:    parseMs,
	}, nil
}

// rollbackAdd undoes a failed or unusable ADD. The CNI spec requires a DEL after a failed ADD: without it the
// host-local lease written before the failure stays on disk and its address can never be allocated again.
//
// 回滚 DEL 同样走 detached 超时 + 并发限流（与 Del 一致）：即使请求已被取消
// （kubelet 超时把 ADD 插件杀掉），回滚也不受取消影响，确保 lease 释放。
func (m *CNIManager) rollbackAdd(ctx context.Context, rt *libcni.RuntimeConf, netnsName string) {
	// 排队（限流）用独立的宽松 detached 预算，等待不消耗执行预算。
	waitCtx, cancelWait := context.WithTimeout(context.WithoutCancel(ctx), cniDelWaitTimeout)
	defer cancelWait()
	release, err := m.acquireDelSlot(waitCtx)
	if err != nil {
		log.Printf("[CNIManager] WARNING: cni del after failed add %s: %v", rt.ContainerID, err)
	} else {
		defer release()
		// 插件执行仍用独立 detached 超时约束单次 DEL。
		execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(ctx), m.delTimeoutOrDefault())
		defer cancelExec()
		if err := m.cniConfig.DelNetworkList(execCtx, m.netConfig, rt); err != nil && !isCleanupNotFound(err) {
			log.Printf("[CNIManager] WARNING: cni del after failed add %s: %v", rt.ContainerID, err)
		}
	}
	_ = netns.DeleteNamed(netnsName)
}

// delTimeoutOrDefault 返回生效的 detached 超时；直接构造的 CNIManager（测试）
// delTimeout 为 0，回退到默认值，避免 WithTimeout(ctx, 0) 立即超时。
func (m *CNIManager) delTimeoutOrDefault() time.Duration {
	if m.delTimeout > 0 {
		return m.delTimeout
	}
	return cniDelDetachedTimeout
}

// acquireDelSlot 获取一个并发 DEL 槽位（方案 1：并发限流）。无槽位时等待，
// 等待窗口受 ctx 约束。返回的释放函数必须在执行结束后调用。
func (m *CNIManager) acquireDelSlot(ctx context.Context) (func(), error) {
	if m.delSem == nil {
		return func() {}, nil
	}
	select {
	case m.delSem <- struct{}{}:
		return func() { <-m.delSem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for cni del slot: %w", ctx.Err())
	}
}

func (m *CNIManager) Del(ctx context.Context, rec *CNIRecord, podCfg *runtime.PodSandboxConfig) error {
	if rec == nil {
		return nil
	}

	// 方案 2（detached 超时）：剥离调用方 ctx 的取消信号，用独立超时执行 DEL，
	// 客户端超时不再 SIGKILL bridge 插件。方案 1（并发限流）的排队等待使用
	// 独立的宽松 detached 预算（cniDelWaitTimeout），不与单次执行预算
	// （cniDelDetachedTimeout）共用——否则高并发大批量删除时后到者会因排队
	// 超时失败并留下半删残留。
	waitCtx, cancelWait := context.WithTimeout(context.WithoutCancel(ctx), cniDelWaitTimeout)
	defer cancelWait()
	release, err := m.acquireDelSlot(waitCtx)
	if err != nil {
		return fmt.Errorf("cni del %s: %w", rec.SandboxID, err)
	}
	defer release()

	execCtx, cancelExec := context.WithTimeout(context.WithoutCancel(ctx), m.delTimeoutOrDefault())
	defer cancelExec()

	rt := m.runtimeConf(rec.SandboxID, rec.NetNSPath, podCfg)
	err = m.cniConfig.DelNetworkList(execCtx, m.netConfig, rt)
	if isCleanupNotFound(err) {
		err = nil
	}
	netnsName := rec.NetNSName
	if netnsName == "" {
		netnsName = filepath.Base(rec.NetNSPath)
	}
	var unmountErr error
	if netnsName != "" && netnsName != "." {
		unmountErr = netns.DeleteNamed(netnsName)
	}
	if isCleanupNotFound(unmountErr) {
		unmountErr = nil
	}
	if unmountErr != nil && !os.IsNotExist(unmountErr) {
		if err != nil {
			return fmt.Errorf("cni del %s: %w; unmount netns: %v", rec.SandboxID, err, unmountErr)
		}
		return fmt.Errorf("unmount netns %s: %w", rec.NetNSPath, unmountErr)
	}
	if err != nil {
		return fmt.Errorf("cni del %s: %w", rec.SandboxID, err)
	}
	return nil
}

// defaultHostLocalDataDir is where the host-local IPAM plugin keeps its leases when dataDir is not configured.
const defaultHostLocalDataDir = "/var/lib/cni/networks"

// leaseDir returns the host-local IPAM directory of this network, which holds one file per allocated address whose
// first line is the owning container ID.
func (m *CNIManager) leaseDir() (string, bool) {
	for _, plugin := range m.netConfig.Plugins {
		var conf struct {
			IPAM struct {
				Type    string `json:"type"`
				DataDir string `json:"dataDir"`
			} `json:"ipam"`
		}
		if err := json.Unmarshal(plugin.Bytes, &conf); err != nil || conf.IPAM.Type != "host-local" {
			continue
		}
		dataDir := conf.IPAM.DataDir
		if dataDir == "" {
			dataDir = defaultHostLocalDataDir
		}
		return filepath.Join(dataDir, m.netConfig.Name), true
	}
	return "", false
}

// ReleaseStaleLeases runs a CNI DEL for every host-local lease of this network whose container is neither being
// created nor in use, and returns how many leases it released. host-local frees an address only on a DEL with the
// same container ID, so a lease left behind by any path that removed the netns without a DEL would otherwise hold
// its address for good and eventually exhaust the pool.
//
// pending is checked before inUse is called: a sandbox counts as pending from before its ADD until after its state
// is persisted, so every live owner is found by one of the two checks. The network is assumed to be used only by
// this process (the deployed configuration gives it its own name and dataDir).
func (m *CNIManager) ReleaseStaleLeases(
	ctx context.Context,
	pending func(containerID string) bool,
	inUse func() (map[string]bool, error),
	dryRun bool,
) (int, error) {
	dir, ok := m.leaseDir()
	if !ok {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read cni lease dir %s: %w", dir, err)
	}

	type lease struct{ ip, containerID string }
	var stale []lease
	for _, entry := range entries {
		ip := entry.Name()
		if entry.IsDir() || net.ParseIP(ip) == nil {
			continue
		}
		content, err := os.ReadFile(filepath.Join(dir, ip))
		if err != nil {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(content), "\r", ""), "\n")
		containerID := strings.TrimSpace(lines[0])
		if containerID == "" {
			continue
		}
		if len(lines) > 1 {
			if ifName := strings.TrimSpace(lines[1]); ifName != "" && ifName != m.ifName {
				continue
			}
		}
		if pending(containerID) {
			continue
		}
		stale = append(stale, lease{ip: ip, containerID: containerID})
	}
	if len(stale) == 0 {
		return 0, nil
	}

	live, err := inUse()
	if err != nil {
		return 0, fmt.Errorf("load cni owners in use: %w", err)
	}

	released := 0
	var errs []error
	for _, l := range stale {
		if live[l.containerID] {
			continue
		}
		if dryRun {
			log.Printf("[CNIManager] dry-run stale lease ip=%s container=%s", l.ip, l.containerID)
			continue
		}
		rec := &CNIRecord{SandboxID: l.containerID}
		if name := m.NetNSName(l.containerID); name != "" {
			if _, err := os.Stat(filepath.Join(m.netNSDir, name)); err == nil {
				rec.NetNSName = name
				rec.NetNSPath = filepath.Join(m.netNSDir, name)
			}
		}
		if err := m.Del(ctx, rec, nil); err != nil {
			errs = append(errs, fmt.Errorf("release cni lease %s of %s: %w", l.ip, l.containerID, err))
			continue
		}
		log.Printf("[CNIManager] released stale cni lease ip=%s container=%s", l.ip, l.containerID)
		released++
	}
	return released, errors.Join(errs...)
}

func (m *CNIManager) runtimeConf(sandboxID string, netnsPath string, podCfg *runtime.PodSandboxConfig) *libcni.RuntimeConf {
	args := [][2]string{{"IgnoreUnknown", "1"}}
	if podCfg != nil && podCfg.GetMetadata() != nil {
		meta := podCfg.GetMetadata()
		args = append(args,
			[2]string{"K8S_POD_NAMESPACE", meta.GetNamespace()},
			[2]string{"K8S_POD_NAME", meta.GetName()},
			[2]string{"K8S_POD_INFRA_CONTAINER_ID", sandboxID},
			[2]string{"K8S_POD_UID", meta.GetUid()},
		)
	}

	return &libcni.RuntimeConf{
		ContainerID: sandboxID,
		NetNS:       netnsPath,
		IfName:      m.ifName,
		Args:        args,
	}
}

func firstIPv4(result *current.Result) (string, string) {
	for _, ipCfg := range result.IPs {
		ip := ipCfg.Address.IP.To4()
		if ip == nil {
			continue
		}
		gateway := ""
		if ipCfg.Gateway != nil {
			gateway = ipCfg.Gateway.String()
		}
		return ip.String(), gateway
	}
	return "", ""
}

// shortID 生成 netns 名用的短 ID。直接截断前 12 字符在批量创建时会碰撞
// （脚本生成的 UID 形如 e2bbulk-direct-100-<idx><epoch><rand>，前 12 字符完全相同），
// 导致不同 sandbox 得到同一个 netns 名、互相 DEL 踩踏，orchestrator 侧报
// "cannot open external network namespace ...: no such file or directory"。
// 超长时改为「前 6 字符 + sha256 前 6 位 hex」，保持确定性且基本唯一。
func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) <= 12 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return id[:6] + hex.EncodeToString(sum[:])[:6]
}

func ensureNetNSLoopbackUp(netnsName string) error {
	cmd := exec.Command("ip", "netns", "exec", netnsName, "ip", "link", "set", "lo", "up")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
