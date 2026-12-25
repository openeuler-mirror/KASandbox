package engine

import (
	"time"

	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const annTemplateID = "e2b.dev/template-id"
const annExposePorts = "e2b.dev/expose-ports" // 新增

// per-sandbox egress 代理注解（设计文档 §3.2/§6.1）：cri-multiplex 从 CRI
// annotations 摘出并入 SandboxConfig.Metadata 透传给 orchestrator；取值校验见
// sandbox_create.go 的 validateEgressConfig。
const (
	annEgressMode     = "cri-multiplex.dev/egress-mode"     // per-sandbox / off；空 = 未指定（由 orchestrator 按 §8.2 推导）
	annEgressUpstream = "cri-multiplex.dev/egress-upstream" // http(s)://[user:pass@]host:port 覆盖节点默认上游；off = 拦截后直连
	annSandboxMIS     = "cri-multiplex.dev/sandbox-mis"     // 沙箱身份（代理进程 env SANDBOX_MIS）；per-sandbox 显式指定时必填
	annEgressProfile  = "cri-multiplex.dev/egress-profile"  // 仅支持 internal（代理进程 env SPOTBOX_PROFILE，缺省同）
	annEgressMitm     = "cri-multiplex.dev/egress-mitm"     // true/false，MITM 门控（默认 true）
)

// egressAnnotationKeys 是需要从 annotations 透传进 cfg.Metadata 的全部 egress 注解 key。
var egressAnnotationKeys = []string{annEgressMode, annEgressUpstream, annSandboxMIS, annEgressProfile, annEgressMitm}

type E2BConfig struct {
	OrchestratorAddr      string
	OrchestratorProxyAddr string
	NodeIP                string
	NodeName              string
	CNI                   CNIConfig
	StateStore            StateStore
	// HostPortPoolStart/HostPortPoolEnd 为 expose-ports 写法①的宿主端口池范围，
	// 由 main 从 SANDBOX_HOSTPORT_POOL_START/END 解析注入；<=0 时用默认 20000/29999。
	HostPortPoolStart int
	HostPortPoolEnd   int
	// HideLabel 形如 "key=value"；非空时，带该 label 的 E2B sandbox 从
	// ListPodSandbox/ListContainers 响应中隐藏（kubelet PLEG/runtimeCache 不可见，
	// 从而不触发孤儿 sandbox 清杀）；为空则保持原有行为。
	HideLabel string
}

type CNIConfig struct {
	Enabled     bool
	ConfDir     string
	BinDir      string
	IfName      string
	NetNSDir    string
	NetNSPrefix string
	// PoolEnabled 为预热池总开关（仅 E2B 引擎使用）；false 时即使 PoolSize>0 也不启用池化。
	PoolEnabled bool
	// PoolSize 为 netns/veth 预热池目标容量（仅 E2B 引擎使用）：
	// 后台预热协程提前完成 CNI ADD（netns 创建 + veth 配对 + IPAM 分配），
	// RunPodSandbox 直接从池中取用，把并发创建时的串行 CNI 开销挡在池外。
	// 0 表示关闭池化，每次创建走实时 CNI ADD。
	PoolSize int
	// PoolPrepareSandboxNet makes the prewarm pool also set up the sandbox
	// network in each pooled netns (taps, default route, ip_forward, tap ARP
	// settings), so the orchestrator skips that work when it creates the
	// sandbox. Needs an orchestrator that detects prepared netns; an older
	// one fails on the existing taps.
	PoolPrepareSandboxNet bool
	// DelTimeout 为单次 CNI DEL 的独立超时（detached，默认 30s）。CNI DEL
	// 会剥离调用方 ctx 的取消信号，用这个超时单独约束插件执行，避免客户端
	// 超时（kubelet/crictl deadline）直接 SIGKILL bridge 插件、留下半删的
	// 规则/租约（由 CleanupManager 重试补齐）。<=0 用默认值。
	DelTimeout time.Duration
	// DelConcurrency 为并发 CNI DEL 上限（默认 16，<=0 表示不限制）。大量
	// 沙箱并发删除时，每次 DEL 都要抢宿主 xtables 锁并扫整张 nat 表，并发
	// 过高会把单次 DEL 拖到超时；这里用一个信号量把并发压到可控范围。
	DelConcurrency int
}

type E2BEngine interface {
	RuntimeEngine
}

func NewE2BEngine(cfg *E2BConfig) E2BEngine {
	return newGRPCE2BEngine(cfg.OrchestratorAddr, cfg.OrchestratorProxyAddr, cfg.NodeIP, cfg.NodeName, cfg.CNI, cfg.StateStore, cfg.HideLabel, cfg.HostPortPoolStart, cfg.HostPortPoolEnd)
}

type e2bState int

const (
	stateRunning e2bState = iota
	stateStopped
	statePaused
	stateRemoved
)

type e2bContainerState int

const (
	containerStateCreated e2bContainerState = iota
	containerStateRunning
	containerStateExited
	containerStateRemoved
)

type podInfo struct {
	sandboxID       string
	e2bSandboxID    string
	podUID          string
	name            string
	namespace       string
	labels          map[string]string
	annotations     map[string]string
	createdAt       time.Time
	joinSeq         uint64 // tracker 发的加入序号，记录实际加入的先后；0 表示旧版本留下的记录
	endedAt         *time.Time
	state           e2bState // 只在持有 podTracker.mu 时读写，锁外用 tracker 的 State、SetState、Persisted
	templateID      string
	buildID         string
	executionID     string
	teamID          string
	nodeName        string
	imageRef        string
	envdAccessToken string

	// 容器元数据（由 CreateContainer 记录，用于 ListContainers/ContainerStatus 返回
	// kubelet PLEG 识别容器所需的 label，如 io.kubernetes.container.name）
	containerLabels      map[string]string
	containerAnnotations map[string]string
	containerName        string
	containerCommand     []string
	containerArgs        []string
	containerStdin       bool
	containerTTY         bool
	containerState       e2bContainerState
	containerCreatedAt   time.Time
	containerStartedAt   time.Time
	containerFinishedAt  time.Time
	containerExitCode    int32

	// 网络信息
	hostIP     string
	hostPort   int // 默认端口 49983 的映射
	podIP      string
	cniEnabled bool
	cniRecord  *CNIRecord

	// 新增：多端口映射
	portMappings []PortMapping // hostPort -> sandboxPort
}

func (p *podInfo) envdSandboxID() string {
	if p == nil {
		return ""
	}
	if p.e2bSandboxID != "" {
		return p.e2bSandboxID
	}
	return p.sandboxID
}

func (p *podInfo) toPodSandboxConfig() *runtime.PodSandboxConfig {
	if p == nil {
		return nil
	}
	return &runtime.PodSandboxConfig{
		Metadata: &runtime.PodSandboxMetadata{
			Name:      p.name,
			Uid:       p.podUID,
			Namespace: p.namespace,
		},
		Labels:      p.labels,
		Annotations: p.annotations,
	}
}

func (p *podInfo) toPersistedState() E2BPodState {
	if p == nil {
		return E2BPodState{}
	}
	return E2BPodState{
		SandboxID:            p.sandboxID,
		E2BSandboxID:         p.e2bSandboxID,
		PodUID:               p.podUID,
		Name:                 p.name,
		Namespace:            p.namespace,
		Labels:               copyStringMap(p.labels),
		Annotations:          copyStringMap(p.annotations),
		CreatedAt:            p.createdAt,
		JoinSeq:              p.joinSeq,
		EndedAt:              p.endedAt,
		State:                p.state,
		TemplateID:           p.templateID,
		BuildID:              p.buildID,
		ExecutionID:          p.executionID,
		TeamID:               p.teamID,
		NodeName:             p.nodeName,
		ImageRef:             p.imageRef,
		EnvdAccessToken:      p.envdAccessToken,
		ContainerLabels:      copyStringMap(p.containerLabels),
		ContainerAnnotations: copyStringMap(p.containerAnnotations),
		ContainerName:        p.containerName,
		ContainerCommand:     append([]string(nil), p.containerCommand...),
		ContainerArgs:        append([]string(nil), p.containerArgs...),
		ContainerStdin:       p.containerStdin,
		ContainerTTY:         p.containerTTY,
		ContainerState:       p.containerState,
		ContainerCreatedAt:   p.containerCreatedAt,
		ContainerStartedAt:   p.containerStartedAt,
		ContainerFinishedAt:  p.containerFinishedAt,
		ContainerExitCode:    p.containerExitCode,
		HostIP:               p.hostIP,
		HostPort:             p.hostPort,
		PodIP:                p.podIP,
		CNIEnabled:           p.cniEnabled,
		CNIRecord:            cloneCNIRecord(p.cniRecord),
		PortMappings:         append([]PortMapping(nil), p.portMappings...),
	}
}

func podInfoFromPersistedState(p E2BPodState) *podInfo {
	info := &podInfo{
		sandboxID:       p.SandboxID,
		e2bSandboxID:    p.E2BSandboxID,
		podUID:          p.PodUID,
		name:            p.Name,
		namespace:       p.Namespace,
		labels:          copyStringMap(p.Labels),
		annotations:     copyStringMap(p.Annotations),
		createdAt:       p.CreatedAt,
		joinSeq:         p.JoinSeq,
		endedAt:         p.EndedAt,
		state:           p.State,
		templateID:      p.TemplateID,
		buildID:         p.BuildID,
		executionID:     p.ExecutionID,
		teamID:          p.TeamID,
		nodeName:        p.NodeName,
		imageRef:        p.ImageRef,
		envdAccessToken: p.EnvdAccessToken,

		containerLabels:      copyStringMap(p.ContainerLabels),
		containerAnnotations: copyStringMap(p.ContainerAnnotations),
		containerName:        p.ContainerName,
		containerCommand:     append([]string(nil), p.ContainerCommand...),
		containerArgs:        append([]string(nil), p.ContainerArgs...),
		containerStdin:       p.ContainerStdin,
		containerTTY:         p.ContainerTTY,
		containerState:       p.ContainerState,
		containerCreatedAt:   p.ContainerCreatedAt,
		containerStartedAt:   p.ContainerStartedAt,
		containerFinishedAt:  p.ContainerFinishedAt,
		containerExitCode:    p.ContainerExitCode,

		hostIP:       p.HostIP,
		hostPort:     p.HostPort,
		podIP:        p.PodIP,
		cniEnabled:   p.CNIEnabled,
		cniRecord:    cloneCNIRecord(p.CNIRecord),
		portMappings: append([]PortMapping(nil), p.PortMappings...),
	}
	return info
}

func cloneCNIRecord(rec *CNIRecord) *CNIRecord {
	if rec == nil {
		return nil
	}
	out := *rec
	out.DNS = append([]string(nil), rec.DNS...)
	out.ResultJSON = append([]byte(nil), rec.ResultJSON...)
	return &out
}
