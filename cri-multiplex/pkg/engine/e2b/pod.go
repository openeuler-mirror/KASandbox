package e2b

import (
	"time"

	"github.com/cri-multiplex/pkg/engine/util"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const annTemplateID = "e2b.dev/template-id"
const annExposePorts = "e2b.dev/expose-ports" // 新增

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
	cniRecord  *util.CNIRecord

	// 新增：多端口映射
	portMappings []util.PortMapping // hostPort -> sandboxPort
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
		EndedAt:              cloneTimePtr(p.endedAt),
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
		PortMappings:         append([]util.PortMapping(nil), p.portMappings...),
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
		portMappings: append([]util.PortMapping(nil), p.PortMappings...),
	}
	return info
}

func cloneCNIRecord(rec *util.CNIRecord) *util.CNIRecord {
	if rec == nil {
		return nil
	}
	out := *rec
	out.DNS = append([]string(nil), rec.DNS...)
	out.ResultJSON = append([]byte(nil), rec.ResultJSON...)
	return &out
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func copyStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
