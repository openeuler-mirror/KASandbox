package util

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
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/containernetworking/cni/libcni"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/vishvananda/netns"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CNIConfig 是 CNI 相关配置；E2B 与 Android 后端各自持有一份。
type CNIConfig struct {
	Enabled     bool
	ConfDir     string
	BinDir      string
	IfName      string
	NetNSDir    string
	NetNSPrefix string
	// PoolEnabled 为预热池总开关（仅 E2B 引擎使用）；false 时即使 PoolSize>0 也不启用池化。
	PoolEnabled bool
	// PoolSize 为 netns/veth 预热池目标容量（仅 E2B 引擎使用）。
	PoolSize int
}

type CNIManager struct {
	confDir  string
	binDir   string
	ifName   string
	netNSDir string
	prefix   string

	cniConfig *libcni.CNIConfig
	netConfig *libcni.NetworkConfigList
}

type CNINetworkManager interface {
	Add(ctx context.Context, sandboxID string, podCfg *runtime.PodSandboxConfig) (*CNIRecord, error)
	Del(ctx context.Context, rec *CNIRecord, podCfg *runtime.PodSandboxConfig) error
	// NetNSName 返回 sandboxID 对应的 netns 名（与 Add 内部一致），
	// 供调用方在 Add 之前提前标记 pending。
	NetNSName(sandboxID string) string
}

// CNILeaseReleaser is implemented by *CNIManager.
type CNILeaseReleaser interface {
	ReleaseStaleLeases(ctx context.Context, pending func(string) bool, inUse func() (map[string]bool, error), dryRun bool) (int, error)
}

var _ CNILeaseReleaser = (*CNIManager)(nil)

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

// DefaultConfDir is the CNI configuration directory of the dedicated e2b network that the deployment writes
// (k8s-deploy.sh, e2b-verify). It is not the node's /etc/cni/net.d: the network there belongs to the cluster CNI, and
// the stale lease release would treat the leases of other pods on it as leaked.
const DefaultConfDir = "/etc/cni/net-e2b.d"

func NewCNIManager(cfg CNIConfig) (*CNIManager, error) {
	if cfg.ConfDir == "" {
		cfg.ConfDir = DefaultConfDir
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

	return &CNIManager{
		confDir:   cfg.ConfDir,
		binDir:    cfg.BinDir,
		ifName:    cfg.IfName,
		netNSDir:  cfg.NetNSDir,
		prefix:    cfg.NetNSPrefix,
		cniConfig: libcni.NewCNIConfig([]string{cfg.BinDir}, newCNIPluginExec()),
		netConfig: netConfig,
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
	return m.prefix + ShortID(sandboxID)
}

func (m *CNIManager) Add(ctx context.Context, sandboxID string, podCfg *runtime.PodSandboxConfig) (*CNIRecord, error) {
	if podCfg == nil || podCfg.GetMetadata() == nil {
		return nil, fmt.Errorf("pod sandbox metadata is required for cni add")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	netnsName := m.NetNSName(sandboxID)
	netnsPath := filepath.Join(m.netNSDir, netnsName)

	netnsStart := time.Now()
	var netnsMs, loUpMs int64
	created := false
	err := OnNetNSThread(func() error {
		ns, err := netns.NewNamed(netnsName)
		if err != nil {
			return fmt.Errorf("create cni netns %s: %w", netnsPath, err)
		}
		defer ns.Close()
		created = true
		netnsMs = time.Since(netnsStart).Milliseconds()
		loUpStart := time.Now()
		if err := setLoopbackUp(); err != nil {
			return fmt.Errorf("enable loopback for %s: %w", netnsPath, err)
		}
		loUpMs = time.Since(loUpStart).Milliseconds()
		return nil
	})
	if err != nil {
		if created {
			_ = DeleteNamedNetNS(netnsName)
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = DeleteNamedNetNS(netnsName)
		return nil, fmt.Errorf("cni add %s: %w", sandboxID, err)
	}

	rt := m.runtimeConf(sandboxID, netnsPath, podCfg)
	pluginStart := time.Now()
	res, err := m.cniConfig.AddNetworkList(ctx, m.netConfig, rt)
	pluginMs := time.Since(pluginStart).Milliseconds()
	if err != nil {
		ctxErr := ctx.Err()
		m.rollbackAdd(ctx, rt, netnsName)
		if ctxErr != nil && !errors.Is(err, ctxErr) {
			return nil, fmt.Errorf("cni add %s: %w: %w", sandboxID, ctxErr, err)
		}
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

// CNIDelTimeout bounds a DEL that no request deadline bounds. The one that undoes a failed ADD runs detached from the
// request so that a cancelled request (for example a kubelet timeout that killed the plugin mid-way) still releases
// what was allocated.
const CNIDelTimeout = 30 * time.Second

type rollbackContextKey struct{}

// WithRollbackContext records ctx as the rollback parent so an outer WithTimeout does not cancel rollback DEL on a
// single attempt timeout, while cancelling ctx (e.g. shutdown) skips or aborts rollback and leaves the netns on disk.
func WithRollbackContext(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, rollbackContextKey{}, ctx)
}

// rollbackAdd undoes a failed or unusable ADD. The CNI spec requires a DEL after a failed ADD: without it the
// host-local lease written before the failure stays on disk and its address can never be allocated again.
func (m *CNIManager) rollbackAdd(ctx context.Context, rt *libcni.RuntimeConf, netnsName string) {
	parent, hasParent := ctx.Value(rollbackContextKey{}).(context.Context)
	if hasParent {
		if parent.Err() != nil {
			log.Printf("[CNIManager] skip cni del after interrupted add %s: %v", rt.ContainerID, parent.Err())
			return
		}
	} else {
		parent = context.WithoutCancel(ctx)
	}
	delCtx, cancel := context.WithTimeout(parent, CNIDelTimeout)
	defer cancel()
	err := m.cniConfig.DelNetworkList(delCtx, m.netConfig, rt)
	delCtxErr := delCtx.Err()
	if delCtxErr == nil && isCleanupNotFound(err) {
		err = nil
	}
	if err != nil {
		log.Printf("[CNIManager] WARNING: cni del after failed add %s: %v", rt.ContainerID, err)
	}
	if err != nil && hasParent && parent.Err() != nil {
		// Rollback DEL was cancelled by shutdown; leave the netns so the next startup cleanup can run a full DEL.
		return
	}
	_ = DeleteNamedNetNS(netnsName)
}

func (m *CNIManager) Del(ctx context.Context, rec *CNIRecord, podCfg *runtime.PodSandboxConfig) error {
	if rec == nil {
		return nil
	}

	rt := m.runtimeConf(rec.SandboxID, rec.NetNSPath, podCfg)
	err := m.cniConfig.DelNetworkList(ctx, m.netConfig, rt)
	delCtxErr := ctx.Err()
	if delCtxErr == nil && isCleanupNotFound(err) {
		err = nil
	}
	if err != nil && delCtxErr != nil && !errors.Is(err, delCtxErr) {
		err = fmt.Errorf("%w: %w", delCtxErr, err)
	}
	netnsName := rec.NetNSName
	if netnsName == "" {
		netnsName = filepath.Base(rec.NetNSPath)
	}
	var unmountErr error
	if netnsName != "" && netnsName != "." {
		unmountErr = DeleteNamedNetNS(netnsName)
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
// is recorded, so every live owner is found by one of the two checks. It is checked again before the DEL, because a
// sandbox can be created again under the ID of a removed one meanwhile. The network is assumed to be used only by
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
		if live[l.containerID] || pending(l.containerID) {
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

// ShortID 生成 netns 名用的短 ID。直接截断前 12 字符在批量创建时会碰撞
// （脚本生成的 UID 形如 e2bbulk-direct-100-<idx><epoch><rand>，前 12 字符完全相同），
// 导致不同 sandbox 得到同一个 netns 名、互相 DEL 踩踏，orchestrator 侧报
// "cannot open external network namespace ...: no such file or directory"。
// 超长时改为「前 6 字符 + sha256 前 6 位 hex」，保持确定性且基本唯一。
func ShortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) <= 12 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return id[:6] + hex.EncodeToString(sum[:])[:6]
}
