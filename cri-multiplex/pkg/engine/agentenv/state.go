package agentenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/cri-multiplex/pkg/engine"
)

const podStatePath = "agentenv.pods"

const (
	criStateCreating       = "creating"
	criStateCleanupPending = "cleanup-pending"
	criStateReady          = "ready"
	criStateNotReady       = "notready"
)

// podRecord 是 agentenv-engine 对 CRI PodSandbox 的本地投影。
// native UUID 仍由 AgentENV Runtime 权威管理；这里只保存路由和 CRI 展示所需事实。
type runtimeNetworkRecord struct {
	Mode      string `json:"mode"`
	PodIP     string `json:"pod_ip,omitempty"`
	NetNSPath string `json:"netns_path,omitempty"`
}

type podRecord struct {
	// RuntimeNetwork 仅记录 Runtime 所有的网络，绝不能传给 CNI DEL。
	RuntimeNetwork        *runtimeNetworkRecord `json:"runtime_network,omitempty"`
	CRISandboxID          string                `json:"cri_sandbox_id"`
	NativeSandboxID       string                `json:"native_sandbox_id,omitempty"`
	RuntimeDeleted        bool                  `json:"runtime_deleted,omitempty"`
	PodUID                string                `json:"pod_uid"`
	Attempt               uint32                `json:"attempt,omitempty"`
	Name                  string                `json:"name"`
	Namespace             string                `json:"namespace"`
	LogDirectory          string                `json:"log_directory,omitempty"`
	TemplateID            string                `json:"template_id"`
	Labels                map[string]string     `json:"labels,omitempty"`
	Annotations           map[string]string     `json:"annotations,omitempty"`
	CNIRecord             json.RawMessage       `json:"cni_record,omitempty"`
	HostPorts             json.RawMessage       `json:"host_ports,omitempty"`
	CreateOperationID     string                `json:"create_operation_id,omitempty"`
	RequestFingerprintHex string                `json:"request_fingerprint_hex,omitempty"`
	LegacyFingerprint     string                `json:"request_fingerprint,omitempty"`
	CreateStartedAt       time.Time             `json:"create_started_at,omitempty"`
	LastError             string                `json:"last_error,omitempty"`
	State                 string                `json:"state"`
	CreatedAt             time.Time             `json:"created_at"`
	UpdatedAt             time.Time             `json:"updated_at,omitempty"`
}

const (
	containerStateCreated = "created"
	containerStateRunning = "running"
	containerStateExited  = "exited"
	containerStateRemoved = "removed"
)

// containerRecord 是 CRI 容器在 AgentENV microVM 内的逻辑投影。
// 容器不会创建新的 VM；命令、镜像和状态只用于满足 kubelet/CRI 语义。
type containerRecord struct {
	ContainerID  string            `json:"container_id"`
	CRISandboxID string            `json:"cri_sandbox_id"`
	Name         string            `json:"name"`
	Attempt      uint32            `json:"attempt"`
	ImageName    string            `json:"image_name"`
	ImageRef     string            `json:"image_ref"`
	State        string            `json:"state"`
	Labels       map[string]string `json:"labels,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	ExitCode     int32             `json:"exit_code,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
	StartedAt    time.Time         `json:"started_at,omitempty"`
	FinishedAt   time.Time         `json:"finished_at,omitempty"`
	UpdatedAt    time.Time         `json:"updated_at,omitempty"`
}

type persistedAgentENVState struct {
	Pods       []podRecord       `json:"pods"`
	Containers []containerRecord `json:"containers,omitempty"`
}

func (e *Engine) restorePods() error {
	if e == nil || e.store == nil {
		return nil
	}
	var state persistedAgentENVState
	found, err := e.store.LoadBackendState(podStatePath, &state)
	if err != nil {
		return fmt.Errorf("agentenv pods: load state: %w", err)
	}
	if !found {
		return nil
	}
	pods := make(map[string]*podRecord, len(state.Pods))
	for i := range state.Pods {
		record := state.Pods[i]
		// 检查旧版持久化记录，创建请求统一使用 Pod UID。
		if id := record.Annotations["sandbox.cri/sandbox-id"]; id != "" && id != record.CRISandboxID && record.PodUID != record.CRISandboxID {
			return fmt.Errorf("agentenv pods: old sandbox ID mapping for %s; drain with the previous version before switching", record.CRISandboxID)
		}
		if record.CRISandboxID == "" {
			return fmt.Errorf("agentenv pods: persisted CRI sandbox id is empty")
		}
		if record.NativeSandboxID == "" && record.State != criStateCreating && record.State != criStateCleanupPending {
			return fmt.Errorf("agentenv pods: persisted native sandbox id is empty for %s in state %s",
				record.CRISandboxID, record.State)
		}
		if _, duplicate := pods[record.CRISandboxID]; duplicate {
			return fmt.Errorf("agentenv pods: duplicate CRI sandbox id %s", record.CRISandboxID)
		}
		record.Labels = cloneStringMap(record.Labels)
		record.Annotations = cloneStringMap(record.Annotations)
		record.HostPorts = append(json.RawMessage(nil), record.HostPorts...)
		if record.CreatedAt.IsZero() {
			record.CreatedAt = time.Now()
		}
		if record.UpdatedAt.IsZero() {
			record.UpdatedAt = record.CreatedAt
		}
		if record.CreateStartedAt.IsZero() && record.State == criStateCreating {
			record.CreateStartedAt = record.CreatedAt
		}
		if legacyNetworkState(record) {
			return fmt.Errorf("agentenv pods: legacy CNI/HostPort state for %s; drain with the previous version before upgrading", record.CRISandboxID)
		}
		if record.RuntimeNetwork != nil {
			if record.RuntimeNetwork.Mode != runtimeManagedNetworkMode {
				return fmt.Errorf("agentenv pods: conflicting network ownership for %s", record.CRISandboxID)
			}
			network := *record.RuntimeNetwork
			record.RuntimeNetwork = &network
		}
		pods[record.CRISandboxID] = &record
	}
	containers := make(map[string]*containerRecord, len(state.Containers))
	for i := range state.Containers {
		record := cloneContainerRecord(&state.Containers[i])
		if record.ContainerID == "" || record.CRISandboxID == "" {
			return fmt.Errorf("agentenv containers: persisted container or sandbox id is empty")
		}
		if _, ok := pods[record.CRISandboxID]; !ok {
			return fmt.Errorf("agentenv containers: container %s references missing sandbox %s",
				record.ContainerID, record.CRISandboxID)
		}
		if !validContainerState(record.State) {
			return fmt.Errorf("agentenv containers: invalid state %q for %s", record.State, record.ContainerID)
		}
		if _, duplicate := containers[record.ContainerID]; duplicate {
			return fmt.Errorf("agentenv containers: duplicate container id %s", record.ContainerID)
		}
		normalizeContainerRecord(record)
		containers[record.ContainerID] = record
	}
	e.podMu.Lock()
	e.pods = pods
	e.containers = containers
	e.podMu.Unlock()
	return nil
}

func (e *Engine) getPod(criSandboxID string) (podRecord, bool) {
	if e == nil || criSandboxID == "" {
		return podRecord{}, false
	}
	e.podMu.RLock()
	defer e.podMu.RUnlock()
	record, ok := e.pods[criSandboxID]
	if !ok {
		return podRecord{}, false
	}
	return *clonePodRecord(record), true
}

func (e *Engine) listPods() []podRecord {
	e.podMu.RLock()
	defer e.podMu.RUnlock()
	out := make([]podRecord, 0, len(e.pods))
	for _, record := range e.pods {
		out = append(out, *clonePodRecord(record))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CRISandboxID < out[j].CRISandboxID })
	return out
}

func validatePodRecord(record podRecord) error {
	if record.CRISandboxID == "" {
		return fmt.Errorf("agentenv pods: CRI sandbox id is required")
	}
	if record.NativeSandboxID == "" && record.State != criStateCreating && record.State != criStateCleanupPending {
		return fmt.Errorf("agentenv pods: native sandbox id is required for state %s", record.State)
	}
	return nil
}

func preparePodRecord(record *podRecord, now time.Time) {
	record.Labels = cloneStringMap(record.Labels)
	record.Annotations = cloneStringMap(record.Annotations)
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	record.UpdatedAt = now
}

// podMutation 将并发的独立投影修改合并落盘，调用方仍等待持久化结果。
type podMutation struct {
	apply   func() (func(), bool)
	routeID string
	done    chan error
}

func (e *Engine) mutatePod(routeID string, apply func() (func(), bool)) error {
	request := podMutation{apply: apply, routeID: routeID, done: make(chan error, 1)}
	e.updateMu.Lock()
	e.updateQueue = append(e.updateQueue, request)
	if !e.updateRunning {
		e.updateRunning = true
		go e.flushPodMutations()
	}
	e.updateMu.Unlock()
	return <-request.done
}

func (e *Engine) flushPodMutations() {
	for {
		e.updateMu.Lock()
		batch := e.updateQueue
		e.updateQueue = nil
		if len(batch) == 0 {
			e.updateRunning = false
			e.updateMu.Unlock()
			return
		}
		e.updateMu.Unlock()
		e.persistPodMutations(batch)
	}
}

func (e *Engine) persistPodMutations(batch []podMutation) {
	e.podMu.Lock()
	rollbacks := make([]func(), 0, len(batch))
	changed := make([]bool, len(batch))
	var routeIDs []string
	for i, request := range batch {
		rollback, ok := request.apply()
		changed[i] = ok
		if ok {
			rollbacks = append(rollbacks, rollback)
			if request.routeID != "" {
				routeIDs = append(routeIDs, request.routeID)
			}
		}
	}
	var err error
	if len(rollbacks) > 0 {
		err = e.persistPodStateLocked(func() {
			for i := len(rollbacks) - 1; i >= 0; i-- {
				rollbacks[i]()
			}
		}, routeIDs...)
	}
	e.podMu.Unlock()
	for i, request := range batch {
		if changed[i] {
			request.done <- err
		} else {
			request.done <- nil
		}
	}
}

func (e *Engine) putPod(record podRecord) error {
	return e.putPodWithRoute(record, "")
}

func (e *Engine) putPodWithRoute(record podRecord, routeID string) error {
	if err := validatePodRecord(record); err != nil {
		return err
	}
	return e.mutatePod(routeID, func() (func(), bool) {
		preparePodRecord(&record, time.Now())
		previous, existed := e.pods[record.CRISandboxID]
		e.pods[record.CRISandboxID] = &record
		return func() {
			if existed {
				e.pods[record.CRISandboxID] = previous
			} else {
				delete(e.pods, record.CRISandboxID)
			}
		}, true
	})
}

func (e *Engine) setPodState(criSandboxID, state string) error {
	return e.setPodStateWithRuntimeDeleted(criSandboxID, state, nil)
}

// setPodRuntimeDeleted 标记 Runtime 已删除，供 RemovePodSandbox 重试 Delete 时复用。
func (e *Engine) setPodRuntimeDeleted(criSandboxID string) error {
	deleted := true
	return e.setPodStateWithRuntimeDeleted(criSandboxID, criStateNotReady, &deleted)
}

func (e *Engine) setPodStateWithRuntimeDeleted(criSandboxID, state string, runtimeDeleted *bool) error {
	return e.mutatePod("", func() (func(), bool) {
		record, ok := e.pods[criSandboxID]
		if !ok {
			return nil, false
		}
		previous := clonePodRecord(record)
		next := clonePodRecord(record)
		now := time.Now()
		next.State = state
		next.UpdatedAt = now
		if runtimeDeleted != nil {
			next.RuntimeDeleted = *runtimeDeleted
		} else if state != criStateNotReady {
			next.RuntimeDeleted = false
		}
		previousContainers := make(map[string]*containerRecord)
		if state == criStateNotReady {
			for id, container := range e.containers {
				if container.CRISandboxID != criSandboxID ||
					(container.State != containerStateCreated && container.State != containerStateRunning) {
					continue
				}
				previousContainers[id] = cloneContainerRecord(container)
				updated := cloneContainerRecord(container)
				updated.State = containerStateExited
				updated.ExitCode = 0
				updated.FinishedAt = now
				updated.UpdatedAt = now
				e.containers[id] = updated
			}
		}
		e.pods[criSandboxID] = next
		return func() {
			e.pods[criSandboxID] = previous
			for id, container := range previousContainers {
				e.containers[id] = container
			}
		}, true
	})
}

type podDeletion struct {
	id       string
	queuedAt time.Time
	done     chan error
}

func (e *Engine) deletePod(criSandboxID string) error {
	request := podDeletion{id: criSandboxID, queuedAt: time.Now(), done: make(chan error, 1)}
	e.deleteMu.Lock()
	e.deleteQueue = append(e.deleteQueue, request)
	if !e.deleteRunning {
		e.deleteRunning = true
		go e.flushPodDeletions()
	}
	e.deleteMu.Unlock()
	return <-request.done
}

func (e *Engine) flushPodDeletions() {
	for {
		e.deleteMu.Lock()
		batch := e.deleteQueue
		e.deleteQueue = nil
		if len(batch) == 0 {
			e.deleteRunning = false
			e.deleteMu.Unlock()
			return
		}
		e.deleteMu.Unlock()
		e.persistPodDeletions(batch)
	}
}

func (e *Engine) persistPodDeletions(batch []podDeletion) {
	e.podMu.Lock()
	persistStarted := time.Now()
	previousPods := make(map[string]*podRecord, len(batch))
	for _, request := range batch {
		if pod, exists := e.pods[request.id]; exists {
			previousPods[request.id] = pod
			delete(e.pods, request.id)
		}
	}

	var err error
	previousContainers := make(map[string]*containerRecord)
	if len(previousPods) > 0 {
		for id, container := range e.containers {
			if _, deleting := previousPods[container.CRISandboxID]; deleting {
				previousContainers[id] = container
				delete(e.containers, id)
			}
		}
		err = e.persistPodStateLocked(func() {
			for id, pod := range previousPods {
				e.pods[id] = pod
			}
			for id, container := range previousContainers {
				e.containers[id] = container
			}
		})
		if err == nil {
			for _, container := range previousContainers {
				e.removeContainerLog(*container)
			}
		}
	}
	persistDuration := time.Since(persistStarted)
	e.podMu.Unlock()

	for _, request := range batch {
		var result error
		if _, deleted := previousPods[request.id]; deleted {
			result = err
			log.Printf("[PerfTrace] sandbox=%s delete_state_lock_ms=%d delete_state_persist_ms=%d delete_state_batch=%d success=%t",
				request.id, persistStarted.Sub(request.queuedAt).Milliseconds(), persistDuration.Milliseconds(), len(previousPods), err == nil)
		}
		request.done <- result
	}
}

// persistPodStateLocked 由调用方持有 podMu，失败时恢复内存投影。
func (e *Engine) persistPodStateLocked(rollback func(), routeIDs ...string) error {
	if e.store == nil {
		return nil
	}
	snapshot := e.snapshotPodStateLocked()
	var err error
	if len(routeIDs) == 0 {
		err = e.store.SaveBackendState(podStatePath, snapshot)
	} else {
		store, ok := e.store.(*engine.JSONStateStore)
		if !ok || store == nil {
			rollback()
			return fmt.Errorf("agentenv pods: shared JSON state store required to persist pod routes")
		}
		err = store.SaveBackendStateWithPodRoutes(podStatePath, snapshot, engine.EngineTypeAgentENV, routeIDs)
	}
	if err != nil {
		rollback()
		// 共享 StateStore 先改内存再落盘，恢复旧快照以免后续写入带入失败状态。
		if restoreErr := e.store.SaveBackendState(podStatePath, e.snapshotPodStateLocked()); restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		return fmt.Errorf("agentenv pods: save state: %w", err)
	}
	return nil
}

func (e *Engine) snapshotPodStateLocked() persistedAgentENVState {
	state := persistedAgentENVState{
		Pods:       make([]podRecord, 0, len(e.pods)),
		Containers: make([]containerRecord, 0, len(e.containers)),
	}
	for _, record := range e.pods {
		state.Pods = append(state.Pods, *clonePodRecord(record))
	}
	for _, record := range e.containers {
		state.Containers = append(state.Containers, *cloneContainerRecord(record))
	}
	sort.Slice(state.Pods, func(i, j int) bool { return state.Pods[i].CRISandboxID < state.Pods[j].CRISandboxID })
	sort.Slice(state.Containers, func(i, j int) bool { return state.Containers[i].ContainerID < state.Containers[j].ContainerID })
	return state
}
func clonePodRecord(record *podRecord) *podRecord {
	if record == nil {
		return nil
	}
	out := *record
	out.Labels = cloneStringMap(record.Labels)
	out.Annotations = cloneStringMap(record.Annotations)
	out.HostPorts = append(json.RawMessage(nil), record.HostPorts...)
	if record.RuntimeNetwork != nil {
		network := *record.RuntimeNetwork
		out.RuntimeNetwork = &network
	}
	out.CNIRecord = append(json.RawMessage(nil), record.CNIRecord...)
	return &out
}

// legacyNetworkState 仅识别旧字段，拒绝带资源的旧状态；不会迁移或清理宿主网络。
func legacyNetworkState(record podRecord) bool {
	cni := string(record.CNIRecord)
	ports := string(record.HostPorts)
	return cni != "" && cni != "null" || ports != "" && ports != "null" && ports != "[]"
}
