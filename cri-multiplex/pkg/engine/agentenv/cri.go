package agentenv

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"path"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	runtimeapi "github.com/cri-multiplex/pkg/agentenv/runtime/v1"
	"github.com/cri-multiplex/pkg/engine"
)

const (
	annTemplate                       = "sandbox.cri/template"
	annAdmittedTemplate               = "aenv.dev/admitted-template"
	templateRefMaxLength              = 512
	defaultCRIOperationTimeoutSeconds = 300
	defaultCRIDeleteTimeoutSeconds    = 60
	// 直连 CRI 保留原有超时。kubelet 管理的 Sandbox 由 Kubernetes 负责终止。
	defaultCRISandboxMaxLengthHours = 24
	kubeletLifecycleKey             = "agentenv.internal/lifecycle"
	kubeletLifecycleValue           = "kubelet"
)

// validateDeleteOperationStatus 防止 Runtime Delete RPC 无 error 但 operation
// 未成功时被 CRI adapter 误判为已完成。UNKNOWN 表示副作用结果不确定，必须保留
// CRI record 并让 kubelet 后续重试。
func validateDeleteOperationStatus(expectedOperationID string, operation *runtimeapi.OperationStatus) error {
	if operation == nil {
		return status.Error(codes.Internal, "AgentENV sandbox delete returned a nil operation status")
	}
	if actual := operation.GetOperationId(); actual != expectedOperationID {
		return status.Errorf(codes.Internal,
			"AgentENV sandbox delete operation id mismatch: got %q, want %q", actual, expectedOperationID)
	}
	state := strings.ToUpper(strings.TrimSpace(operation.GetState()))
	if state == "SUCCEEDED" {
		return nil
	}
	detail := strings.TrimSpace(operation.GetErrorMessage())
	if code := strings.TrimSpace(operation.GetErrorCode()); code != "" {
		if detail != "" {
			detail = code + ": " + detail
		} else {
			detail = code
		}
	}
	if detail == "" {
		detail = "no error detail"
	}
	return status.Errorf(codes.Unavailable,
		"AgentENV sandbox delete operation %s did not succeed: state=%s detail=%s",
		expectedOperationID, state, detail)
}

type createPlan struct {
	criID       string
	podUID      string
	attempt     uint32
	managed     bool
	name        string
	namespace   string
	templateID  string
	labels      map[string]string
	annotations map[string]string
	podConfig   *runtime.PodSandboxConfig
	spec        *runtimeapi.SandboxSpec
}

// RunPodSandbox 是 AgentENV 的 CRI 创建主路径，只接受 template source。
func (e *Engine) RunPodSandbox(ctx context.Context, req *runtime.RunPodSandboxRequest) (*runtime.RunPodSandboxResponse, error) {
	return e.runPodSandbox(ctx, req, e.putPod)
}

// RunPodSandboxWithRoute 在共用状态文件时，把新建 Pod 的 ready 状态与路由一并持久化。
func (e *Engine) RunPodSandboxWithRoute(ctx context.Context, req *runtime.RunPodSandboxRequest, routes *engine.RouteTable) (*runtime.RunPodSandboxResponse, bool, error) {
	store, ok := e.store.(*engine.JSONStateStore)
	if !ok || !routes.UsesJSONStateStore(store) {
		resp, err := e.RunPodSandbox(ctx, req)
		return resp, false, err
	}
	routeSaved := false
	resp, err := e.runPodSandbox(ctx, req, func(record podRecord) error {
		if err := e.putPodWithRoute(record, record.CRISandboxID); err != nil {
			return err
		}
		routes.SetPodInMemory(record.CRISandboxID, engine.EngineTypeAgentENV)
		routeSaved = true
		return nil
	})
	return resp, routeSaved, err
}

func (e *Engine) runPodSandbox(ctx context.Context, req *runtime.RunPodSandboxRequest, persistReady func(podRecord) error) (*runtime.RunPodSandboxResponse, error) {
	plan, err := buildCreatePlan(req)
	if err != nil {
		return nil, err
	}
	if err := validatePodPorts(plan); err != nil {
		return nil, err
	}
	if err := e.ensureClients(); err != nil {
		return nil, e.mapRuntimeError(err)
	}
	lockStarted := time.Now()
	unlock, err := e.lockSandbox(ctx, plan.criID)
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer unlock()
	lockWaitMs := time.Since(lockStarted).Milliseconds()

	fingerprint, err := requestFingerprint(plan.spec)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "fingerprint AgentENV create request: %v", err)
	}
	if existing, ok := e.getPod(plan.criID); ok {
		if existing.PodUID != plan.podUID {
			return nil, status.Error(codes.AlreadyExists, "sandbox id belongs to another Pod")
		}
		if !matchesCreateRequest(existing, plan, fingerprint) {
			return nil, status.Errorf(codes.AlreadyExists,
				"AgentENV sandbox %s already has a different create request", plan.criID)
		}
		if existing.State == criStateCleanupPending {
			return nil, status.Error(codes.Unavailable, "previous AgentENV sandbox cleanup is pending")
		}
		if existing.NativeSandboxID != "" {
			var info *runtimeapi.SandboxInfo
			if !existing.RuntimeDeleted {
				info, err = e.getRuntimeSandbox(ctx, existing.NativeSandboxID)
				if err != nil {
					return nil, err
				}
			}
			if info != nil {
				if info.GetPhase() == runtimeapi.SandboxPhase_PAUSED || info.GetPhase() == runtimeapi.SandboxPhase_RESUMING {
					if plan.managed || existing.kubeletManaged() {
						return nil, status.Error(codes.FailedPrecondition, "resume is not supported for kubelet-managed AgentENV sandboxes")
					}
					if err := e.resumePodSandbox(ctx, &existing); err != nil {
						return nil, err
					}
				}
				previousNetwork := existing.RuntimeNetwork
				if err := e.refreshRuntimeNetwork(ctx, &existing); err != nil {
					return nil, err
				}
				if err := e.ensurePodNetwork(existing); err != nil {
					return nil, err
				}
				if existing.State != criStateReady || existing.LastError != "" || existing.RequestFingerprintHex == "" ||
					existing.RuntimeNetwork != previousNetwork {
					existing.State = criStateReady
					existing.LastError = ""
					existing.RequestFingerprintHex = hex.EncodeToString(fingerprint)
					existing.LegacyFingerprint = ""
					if err := e.putPod(existing); err != nil {
						return nil, status.Errorf(codes.Internal, "persist recovered AgentENV sandbox: %v", err)
					}
				}
				return &runtime.RunPodSandboxResponse{PodSandboxId: existing.CRISandboxID}, nil
			}
			if err := e.rollbackPodCreate(ctx, existing); err != nil {
				return nil, status.Errorf(codes.Internal,
					"reclaim stale AgentENV sandbox %s: %v", existing.CRISandboxID, err)
			}
		} else {
			return e.completePodCreate(ctx, plan, existing, fingerprint, persistReady)
		}
	}
	now := time.Now()
	// 同一次创建的重试沿用持久化的操作 ID，重建则使用新的 ID。
	operationID := "cri-create-v2:" + rand.Text()
	record := podRecord{
		CRISandboxID:          plan.criID,
		PodUID:                plan.podUID,
		Attempt:               plan.attempt,
		Name:                  plan.name,
		Namespace:             plan.namespace,
		LogDirectory:          plan.podConfig.GetLogDirectory(),
		TemplateID:            plan.templateID,
		Labels:                cloneStringMap(plan.labels),
		Annotations:           cloneStringMap(plan.annotations),
		CreateOperationID:     operationID,
		RequestFingerprintHex: hex.EncodeToString(fingerprint),
		CreateStartedAt:       now,
		State:                 criStateCreating,
		CreatedAt:             now,
	}
	record.RuntimeNetwork = &runtimeNetworkRecord{Mode: runtimeManagedNetworkMode}
	if err := e.putPod(record); err != nil {
		return nil, status.Errorf(codes.Internal, "persist pending AgentENV CRI sandbox: %v", err)
	}
	completeStarted := time.Now()
	response, err := e.completePodCreate(ctx, plan, record, fingerprint, persistReady)
	log.Printf("[PerfTrace] sandbox=%s network_mode=runtime-managed lock_wait_ms=%d runpod_total_ms=%d success=%t", plan.criID, lockWaitMs, time.Since(completeStarted).Milliseconds(), err == nil)
	return response, err
}
func matchesCreateRequest(record podRecord, plan *createPlan, fingerprint []byte) bool {
	if record.RequestFingerprintHex != "" {
		return record.RequestFingerprintHex == hex.EncodeToString(fingerprint)
	}
	if record.LegacyFingerprint == string(fingerprint) {
		return true
	}
	// 旧版把 SHA-256 原始字节直接写成 JSON 字符串。无法无损读回时，
	// 用旧投影中的创建参数校验，避免把同 UID 的不同请求错误地当作重试。
	legacyManaged := plan.managed && record.NativeSandboxID != "" &&
		record.CreateOperationID == "cri-create:"+plan.criID
	if !legacyManaged && len(record.LegacyFingerprint) == sha256.Size &&
		!strings.ContainsRune(record.LegacyFingerprint, '\uFFFD') {
		return false
	}
	sameTemplate := record.TemplateID == plan.templateID
	if legacyManaged && record.Annotations[annTemplate] != "" &&
		record.Annotations[annTemplate] == plan.annotations[annTemplate] {
		sameTemplate = true
	}
	return sameTemplate && record.Name == plan.name && record.Namespace == plan.namespace &&
		record.Attempt == plan.attempt && record.kubeletManaged() == plan.managed
}

func (e *Engine) completePodCreate(ctx context.Context, plan *createPlan, record podRecord, fingerprint []byte, persistReady func(podRecord) error) (*runtime.RunPodSandboxResponse, error) {
	adapterStarted := time.Now()
	plan.spec.RuntimeNetwork = nil
	createCtx, cancel := context.WithTimeout(ctx, defaultCRIOperationTimeoutSeconds*time.Second)
	defer cancel()
	deadline, _ := createCtx.Deadline()
	remaining := time.Until(deadline)
	if createCtx.Err() != nil {
		return nil, status.FromContextError(createCtx.Err()).Err()
	}
	if remaining <= 0 {
		return nil, status.Error(codes.DeadlineExceeded, "AgentENV create deadline elapsed")
	}
	timeoutSeconds := uint64((remaining + time.Second - 1) / time.Second)
	runtimeCreateStarted := time.Now()
	response, err := e.lifecycle.Create(createCtx, &runtimeapi.SandboxCreateRequest{
		OperationId:        record.CreateOperationID,
		RequestFingerprint: fingerprint,
		Spec:               plan.spec,
		TimeoutSeconds:     timeoutSeconds,
	})
	if err != nil {
		if createCtx.Err() != nil {
			return nil, e.keepPendingCreate(record, status.FromContextError(createCtx.Err()).Err())
		}
		mapped := e.mapRuntimeError(err)
		switch status.Code(mapped) {
		case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable, codes.Unknown:
			return nil, e.keepPendingCreate(record, mapped)
		default:
			return nil, e.rollbackFailedCreate(ctx, record, mapped)
		}
	}
	runtimeCreateMs := time.Since(runtimeCreateStarted).Milliseconds()

	info := response.GetSandbox()
	nativeID := info.GetNativeSandboxId()
	if nativeID == "" {
		recovered, recoverErr := e.findRuntimeSandboxByProduct(ctx, plan.criID)
		if recoverErr != nil {
			return nil, e.rollbackFailedCreate(ctx, record, recoverErr)
		}
		if recovered != nil {
			nativeID = recovered.GetNativeSandboxId()
		}
	}
	if nativeID == "" {
		cause := status.Error(codes.Internal, "AgentENV Runtime returned an empty native sandbox id")
		return nil, e.rollbackFailedCreate(ctx, record, cause)
	}
	if productID := info.GetProductSandboxId(); productID != "" && productID != plan.criID {
		cause := status.Errorf(codes.Internal,
			"AgentENV Runtime returned product sandbox id %q, want %q", productID, plan.criID)
		record.NativeSandboxID = nativeID
		return nil, e.rollbackFailedCreate(ctx, record, cause)
	}

	record.NativeSandboxID = nativeID
	if err := ctx.Err(); err != nil {
		return nil, e.keepPendingCreate(record, status.FromContextError(err).Err())
	}
	networkStarted := time.Now()
	networkSource := "create_response"
	var networkErr error
	if network := response.GetNetwork(); network != nil {
		if info.GetNativeSandboxId() != nativeID || info.GetPhase() != runtimeapi.SandboxPhase_RUNNING {
			networkErr = status.Error(codes.FailedPrecondition, "Runtime returned network for a different or non-running sandbox")
		} else {
			networkErr = e.applyRuntimeNetworkFacts(&record, network.GetMode(), network.GetPodIp(), network.GetNetnsPath())
		}
	} else {
		// 旧 Runtime 可能省略网络字段，兼容路径仍在创建返回前补齐网络。
		networkSource = "get_runtime"
		networkErr = e.refreshRuntimeNetwork(ctx, &record)
	}
	networkRefreshUs := time.Since(networkStarted).Microseconds()
	if networkErr != nil {
		if ctx.Err() != nil {
			return nil, e.keepPendingCreate(record, status.FromContextError(ctx.Err()).Err())
		}
		if retryableNetworkRead(networkErr) {
			return nil, e.keepPendingCreate(record, networkErr)
		}
		return nil, e.rollbackFailedCreate(ctx, record, networkErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, e.keepPendingCreate(record, status.FromContextError(err).Err())
	}
	record.State = criStateReady
	record.LastError = ""
	record.RequestFingerprintHex = hex.EncodeToString(fingerprint)
	record.LegacyFingerprint = ""
	persistStarted := time.Now()
	if err := persistReady(record); err != nil {
		return nil, e.rollbackFailedCreate(ctx, record,
			status.Errorf(codes.Internal, "persist AgentENV CRI sandbox state: %v", err))
	}
	persistMs := time.Since(persistStarted).Milliseconds()
	log.Printf("[PerfTrace] sandbox=%s native=%s runtime_create_ms=%d network_source=%s network_refresh_us=%d persist_ms=%d adapter_total_ms=%d",
		plan.criID, nativeID, runtimeCreateMs,
		networkSource, networkRefreshUs, persistMs, time.Since(adapterStarted).Milliseconds())
	return &runtime.RunPodSandboxResponse{PodSandboxId: plan.criID}, nil
}

func retryableNetworkRead(err error) bool {
	switch status.Code(err) {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable, codes.ResourceExhausted, codes.Unknown:
		return true
	default:
		return false
	}
}

func (e *Engine) keepPendingCreate(record podRecord, cause error) error {
	record.LastError = cause.Error()
	if err := e.putPod(record); err != nil {
		return status.Errorf(codes.Internal, "persist pending AgentENV create: %v; original: %v", err, cause)
	}
	return cause
}

func (e *Engine) rollbackFailedCreate(ctx context.Context, record podRecord, cause error) error {
	if err := e.rollbackPodCreate(ctx, record); err != nil {
		return status.Errorf(codes.Internal, "%v; rollback failed: %v", cause, err)
	}
	return cause
}

// rollbackPodCreate 回收一次未完成 Create 的全部资源；失败时保留 cleanup-pending 供后续 CRI 清理重试。
func (e *Engine) rollbackPodCreate(ctx context.Context, record podRecord) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCRIDeleteTimeoutSeconds*time.Second)
	defer cancel()
	var errs []error
	if record.NativeSandboxID != "" && !record.RuntimeDeleted {
		if err := e.deleteRuntimeSandbox(rollbackCtx, record.NativeSandboxID); err != nil {
			errs = append(errs, fmt.Errorf("delete Runtime sandbox: %w", err))
		}
	}
	if len(errs) > 0 {
		record.State = criStateCleanupPending
		record.LastError = errors.Join(errs...).Error()
		if persistErr := e.putPod(record); persistErr != nil {
			errs = append(errs, fmt.Errorf("persist cleanup-pending state: %w", persistErr))
		}
		return errors.Join(errs...)
	}

	record.State = criStateCleanupPending
	record.LastError = ""
	record.RuntimeDeleted = record.NativeSandboxID != ""
	if err := e.putPod(record); err != nil {
		return fmt.Errorf("persist completed rollback: %w", err)
	}
	if err := e.deletePod(record.CRISandboxID); err != nil {
		return err
	}
	return nil
}

func (e *Engine) findRuntimeSandboxByProduct(ctx context.Context, productID string) (*runtimeapi.SandboxInfo, error) {
	if productID == "" {
		return nil, nil
	}
	response, err := e.lifecycle.List(ctx, &runtimeapi.SandboxListRequest{
		IncludePaused:    true,
		ProductSandboxId: productID,
	})
	if err != nil {
		return nil, e.mapRuntimeError(err)
	}
	for _, info := range response.GetSandboxes() {
		if info.GetProductSandboxId() == productID && info.GetNativeSandboxId() != "" {
			return info, nil
		}
	}
	return nil, nil
}
func (e *Engine) PodSandboxStatus(ctx context.Context, req *runtime.PodSandboxStatusRequest) (*runtime.PodSandboxStatusResponse, error) {
	criID := req.GetPodSandboxId()
	if criID == "" {
		return nil, status.Error(codes.InvalidArgument, "pod sandbox id is required")
	}
	unlock, err := e.lockSandbox(ctx, criID)
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer unlock()
	record, found := e.getPod(criID)
	if !found {
		return nil, status.Errorf(codes.NotFound, "AgentENV pod sandbox %s not found", criID)
	}

	previousNetwork := record.RuntimeNetwork
	state := criStateNotReady
	if record.NativeSandboxID != "" {
		if err := e.ensureClients(); err != nil {
			return nil, e.mapRuntimeError(err)
		}
		info, err := e.lifecycle.Get(ctx, &runtimeapi.SandboxGetRequest{NativeSandboxId: record.NativeSandboxID})
		if err == nil {
			networkReady, err := e.currentPodNetworkReady(ctx, &record)
			if err != nil {
				return nil, err
			}
			if info.GetPhase() == runtimeapi.SandboxPhase_RUNNING && networkReady {
				state = criStateReady
			}
		} else if status.Code(e.mapRuntimeError(err)) != codes.NotFound {
			return nil, e.mapRuntimeError(err)
		}
	}
	if record.State != criStateCreating && record.State != criStateCleanupPending && (record.State != state || record.RuntimeNetwork != previousNetwork) {
		record.State = state
		var err error
		if state == criStateReady {
			err = e.putPod(record)
		} else {
			err = e.setPodState(criID, state)
		}
		if err != nil {
			return nil, status.Errorf(codes.Internal, "persist AgentENV CRI sandbox state: %v", err)
		}
	}
	createdAt := record.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	network := &runtime.PodSandboxNetworkStatus{}
	if podIP := podIPFromRecord(record); podIP != "" && !record.RuntimeDeleted && record.State == criStateReady {
		network.Ip = podIP
	}
	return &runtime.PodSandboxStatusResponse{
		Status: &runtime.PodSandboxStatus{
			Id:             record.CRISandboxID,
			Metadata:       podMetadata(record),
			State:          criState(record.State),
			CreatedAt:      createdAt.UnixNano(),
			Network:        network,
			Labels:         cloneStringMap(record.Labels),
			Annotations:    cloneStringMap(record.Annotations),
			RuntimeHandler: string(engine.EngineTypeAgentENV),
		},
		Timestamp: time.Now().UnixNano(),
	}, nil
}

func (e *Engine) ListPodSandbox(ctx context.Context, req *runtime.ListPodSandboxRequest) (*runtime.ListPodSandboxResponse, error) {
	records := e.listPods()
	if len(records) == 0 {
		return &runtime.ListPodSandboxResponse{}, nil
	}
	if err := e.ensureClients(); err != nil {
		return nil, e.mapRuntimeError(err)
	}
	runtimeStates := make(map[string]*runtimeapi.SandboxInfo)
	response, err := e.lifecycle.List(ctx, &runtimeapi.SandboxListRequest{IncludePaused: true})
	if err != nil {
		return nil, e.mapRuntimeError(err)
	}
	for _, info := range response.GetSandboxes() {
		runtimeStates[info.GetNativeSandboxId()] = info
	}

	filter := req.GetFilter()
	reveal := e.revealsFromCRIList(filter.GetLabelSelector())
	items := make([]*runtime.PodSandbox, 0, len(records))
	for _, record := range records {
		if !reveal && e.hidesFromCRIList(record) {
			continue
		}
		state := criStateNotReady
		if info, ok := runtimeStates[record.NativeSandboxID]; ok {
			if info.GetPhase() == runtimeapi.SandboxPhase_RUNNING {
				networkReady, err := e.currentPodNetworkReady(ctx, &record)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "check AgentENV pod network: %v", err)
				}
				if networkReady {
					state = criStateReady
				} else {
					state = criStateNotReady
				}
			} else {
				state = criStateNotReady
			}
		}
		if filter.GetId() != "" && filter.GetId() != record.CRISandboxID {
			continue
		}
		if filter.GetState() != nil && filter.GetState().GetState() != criState(state) {
			continue
		}
		if !labelsMatch(record.Labels, filter.GetLabelSelector()) {
			continue
		}
		items = append(items, &runtime.PodSandbox{
			Id:             record.CRISandboxID,
			Metadata:       podMetadata(record),
			State:          criState(state),
			CreatedAt:      record.CreatedAt.UnixNano(),
			Labels:         cloneStringMap(record.Labels),
			Annotations:    cloneStringMap(record.Annotations),
			RuntimeHandler: string(engine.EngineTypeAgentENV),
		})
	}
	return &runtime.ListPodSandboxResponse{Items: items}, nil
}
func (e *Engine) StopPodSandbox(ctx context.Context, req *runtime.StopPodSandboxRequest) (resp *runtime.StopPodSandboxResponse, retErr error) {
	criID := req.GetPodSandboxId()
	lockStarted := time.Now()
	unlock, err := e.lockSandbox(ctx, criID)
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer unlock()
	lockWaitMs := time.Since(lockStarted).Milliseconds()
	started := time.Now()
	defer func() {
		log.Printf("[PerfTrace] sandbox=%s stop_total_ms=%d lock_wait_ms=%d success=%t",
			criID, time.Since(started).Milliseconds(), lockWaitMs, retErr == nil)
	}()
	deletedRuntime, err := e.stopPodSandboxLocked(ctx, criID)
	if err != nil {
		return nil, err
	}
	if deletedRuntime {
		if err := e.setPodRuntimeDeleted(criID); err != nil {
			return nil, status.Errorf(codes.Internal, "persist stopped AgentENV CRI sandbox: %v", err)
		}
	}
	return &runtime.StopPodSandboxResponse{}, nil
}

// stopPodSandboxLocked 确认本次 Runtime Delete 的结果，调用方按 Stop 或 Remove 提交投影。
func (e *Engine) stopPodSandboxLocked(ctx context.Context, criID string) (bool, error) {
	if criID == "" {
		return false, status.Error(codes.InvalidArgument, "pod sandbox id is required")
	}
	record, found := e.getPod(criID)
	if !found || (record.State == criStateNotReady && record.RuntimeDeleted) {
		return false, nil
	}
	if record.NativeSandboxID == "" {
		if record.CreateOperationID != "" {
			// 创建可能仍在 Runtime 中完成，保留操作记录供对账。
			if record.State != criStateCleanupPending {
				record.State = criStateCleanupPending
				if err := e.putPod(record); err != nil {
					return false, status.Errorf(codes.Internal, "persist pending AgentENV cleanup: %v", err)
				}
			}
		} else if err := e.deletePod(criID); err != nil {
			return false, status.Errorf(codes.Internal, "remove incomplete AgentENV sandbox: %v", err)
		}
		return false, nil
	}
	if err := e.ensureClients(); err != nil {
		return false, e.mapRuntimeError(err)
	}
	// CRI ID 可复用。新版键绑定原生实例，并满足 Runtime 的操作键长度限制。
	operationID := fmt.Sprintf("cri-stop-v2:%x", sha256.Sum256([]byte(criID+"\x00"+record.NativeSandboxID)))
	deleteStarted := time.Now()
	operation, err := e.lifecycle.Delete(ctx, &runtimeapi.SandboxDeleteRequest{
		OperationId:     operationID,
		NativeSandboxId: record.NativeSandboxID,
		TimeoutSeconds:  defaultCRIDeleteTimeoutSeconds,
	})
	deleteOK := err == nil || status.Code(e.mapRuntimeError(err)) == codes.NotFound
	log.Printf("[PerfTrace] sandbox=%s runtime_delete_ms=%d success=%t",
		criID, time.Since(deleteStarted).Milliseconds(), deleteOK)
	if err != nil && status.Code(e.mapRuntimeError(err)) != codes.NotFound {
		return false, e.mapRuntimeError(err)
	}
	if err == nil {
		if err := validateDeleteOperationStatus(operationID, operation); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (e *Engine) RemovePodSandbox(ctx context.Context, req *runtime.RemovePodSandboxRequest) (resp *runtime.RemovePodSandboxResponse, retErr error) {
	criID := req.GetPodSandboxId()
	lockStarted := time.Now()
	unlock, err := e.lockSandbox(ctx, criID)
	if err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer unlock()
	lockWaitMs := time.Since(lockStarted).Milliseconds()
	removeStarted := time.Now()
	defer func() {
		log.Printf("[PerfTrace] sandbox=%s remove_total_ms=%d lock_wait_ms=%d success=%t",
			criID, time.Since(removeStarted).Milliseconds(), lockWaitMs, retErr == nil)
	}()
	deletedRuntime, err := e.stopPodSandboxLocked(ctx, criID)
	if err != nil {
		return nil, err
	}
	if record, found := e.getPod(criID); !found || (record.State == criStateCleanupPending && record.NativeSandboxID == "") {
		return &runtime.RemovePodSandboxResponse{}, nil
	}
	if err := e.deletePod(criID); err != nil {
		if deletedRuntime {
			// 删除投影失败时记住 Runtime 已删除，避免重试再次发送 Delete。
			if persistErr := e.setPodRuntimeDeleted(criID); persistErr != nil {
				err = errors.Join(err, fmt.Errorf("persist stopped AgentENV CRI sandbox: %w", persistErr))
			}
		}
		return nil, status.Errorf(codes.Internal, "remove AgentENV CRI sandbox: %v", err)
	}
	return &runtime.RemovePodSandboxResponse{}, nil
}
func buildCreatePlan(req *runtime.RunPodSandboxRequest) (*createPlan, error) {
	if req == nil || req.GetConfig() == nil || req.GetConfig().GetMetadata() == nil {
		return nil, status.Error(codes.InvalidArgument, "pod sandbox config and metadata are required")
	}
	config := req.GetConfig()
	meta := config.GetMetadata()
	templateID := strings.TrimSpace(config.GetAnnotations()[annTemplate])
	if templateID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "%s is required", annTemplate)
	}
	if len(templateID) > templateRefMaxLength {
		return nil, status.Errorf(codes.InvalidArgument, "%s exceeds %d bytes", annTemplate, templateRefMaxLength)
	}
	if meta.GetUid() == "" {
		return nil, status.Error(codes.InvalidArgument, "pod sandbox UID is required")
	}

	autoPause := false
	criID := meta.GetUid()
	managed := kubeletPodLogDirectory(config.GetLogDirectory(), meta.GetNamespace(), meta.GetName(), meta.GetUid())
	if pinned := config.GetAnnotations()[annAdmittedTemplate]; managed && pinned != "" {
		if len(pinned) > templateRefMaxLength {
			return nil, status.Errorf(codes.InvalidArgument, "%s exceeds %d bytes", annAdmittedTemplate, templateRefMaxLength)
		}
		templateID = pinned
	}
	if managed && meta.GetAttempt() > 0 {
		criID = fmt.Sprintf("%s.%d", criID, meta.GetAttempt())
	}
	plan := &createPlan{
		criID:       criID,
		podUID:      meta.GetUid(),
		attempt:     meta.GetAttempt(),
		managed:     managed,
		name:        meta.GetName(),
		namespace:   meta.GetNamespace(),
		templateID:  templateID,
		labels:      cloneStringMap(config.GetLabels()),
		annotations: cloneStringMap(config.GetAnnotations()),
		podConfig:   config,
		spec: &runtimeapi.SandboxSpec{
			ProductSandboxId: criID,
			Alias:            meta.GetName(),
			Source: &runtimeapi.SandboxSource{Kind: &runtimeapi.SandboxSource_Template{Template: &runtimeapi.TemplateSource{
				TemplateId: templateID,
			}}},
			Resources:             &runtimeapi.ResourceSpec{},
			MaxSandboxLengthHours: defaultCRISandboxMaxLengthHours,
			AutoPause:             &autoPause,
			AutoResume:            &runtimeapi.AutoResumeConfig{},
		},
	}
	if managed {
		plan.spec.MaxSandboxLengthHours = 0
		plan.spec.Metadata = map[string]string{kubeletLifecycleKey: kubeletLifecycleValue}
	}
	return plan, nil
}

// kubelet 按 namespace_name_uid 生成 CRI Pod 日志目录，根目录可由集群配置。
func kubeletPodLogDirectory(directory, namespace, name, uid string) bool {
	return namespace != "" && name != "" && uid != "" && path.IsAbs(directory) &&
		path.Base(directory) == namespace+"_"+name+"_"+uid
}

func (record podRecord) kubeletManaged() bool {
	return kubeletPodLogDirectory(record.LogDirectory, record.Namespace, record.Name, record.PodUID)
}

func (e *Engine) getRuntimeSandbox(ctx context.Context, nativeID string) (*runtimeapi.SandboxInfo, error) {
	info, err := e.lifecycle.Get(ctx, &runtimeapi.SandboxGetRequest{NativeSandboxId: nativeID})
	if err == nil {
		if info == nil {
			return nil, status.Error(codes.Internal, "AgentENV Runtime returned no sandbox")
		}
		return info, nil
	}
	mapped := e.mapRuntimeError(err)
	if status.Code(mapped) == codes.NotFound {
		return nil, nil
	}
	return nil, mapped
}

func (e *Engine) resumePodSandbox(ctx context.Context, record *podRecord) error {
	// 恢复后可能分配新的网络槽位。先持久化空地址，确保响应丢失后仍可重新读取。
	record.State = criStateNotReady
	record.RuntimeNetwork = &runtimeNetworkRecord{Mode: runtimeManagedNetworkMode}
	if err := e.putPod(*record); err != nil {
		return status.Errorf(codes.Internal, "persist resuming AgentENV sandbox: %v", err)
	}
	response, err := e.admin.Resume(ctx, &runtimeapi.SandboxResumeRequest{NativeSandboxId: record.NativeSandboxID})
	if err != nil {
		return e.mapRuntimeError(err)
	}
	if sandbox := response.GetSandbox(); sandbox.GetNativeSandboxId() != record.NativeSandboxID || sandbox.GetPhase() != runtimeapi.SandboxPhase_RUNNING {
		return status.Error(codes.Internal, "AgentENV Runtime did not resume the requested sandbox")
	}
	return nil
}

func (e *Engine) deleteRuntimeSandbox(ctx context.Context, nativeID string) error {
	if nativeID == "" {
		return nil
	}
	// Runtime 按原生 ID 串行处理幂等删除。新操作可重试上一次已落盘的失败。
	operationID := "cri-rollback-v2:" + rand.Text()
	operation, err := e.lifecycle.Delete(ctx, &runtimeapi.SandboxDeleteRequest{
		OperationId:     operationID,
		NativeSandboxId: nativeID,
		TimeoutSeconds:  defaultCRIDeleteTimeoutSeconds,
	})
	if err != nil && status.Code(e.mapRuntimeError(err)) != codes.NotFound {
		return e.mapRuntimeError(err)
	}
	if err == nil {
		return validateDeleteOperationStatus(operationID, operation)
	}
	return nil
}
func podMetadata(record podRecord) *runtime.PodSandboxMetadata {
	return &runtime.PodSandboxMetadata{
		Name:      record.Name,
		Uid:       record.PodUID,
		Namespace: record.Namespace,
		Attempt:   record.Attempt,
	}
}

func criState(state string) runtime.PodSandboxState {
	if state == criStateReady {
		return runtime.PodSandboxState_SANDBOX_READY
	}
	return runtime.PodSandboxState_SANDBOX_NOTREADY
}

func labelsMatch(labels, selector map[string]string) bool {
	for key, value := range selector {
		if labels[key] != value {
			return false
		}
	}
	return true
}

func unimplemented(method string) error {
	return status.Errorf(codes.Unimplemented, "AgentENV CRI method %s is not implemented", method)
}

func (e *Engine) GetContainerEvents(context.Context, *runtime.GetEventsRequest, ...grpc.CallOption) (runtime.RuntimeService_GetContainerEventsClient, error) {
	return nil, unimplemented("GetContainerEvents")
}

const runtimeManagedNetworkMode = "runtime-managed"

// validatePodPorts 允许 containerPort 声明，但拒绝额外宿主端口绑定。
func validatePodPorts(plan *createPlan) error {
	if plan == nil || plan.podConfig == nil {
		return status.Error(codes.InvalidArgument, "pod sandbox config is required")
	}
	for _, mapping := range plan.podConfig.GetPortMappings() {
		if mapping.GetHostPort() != 0 {
			return status.Error(codes.InvalidArgument, "HostPort is not supported with AgentENV runtime-managed networking; use the AgentENV proxy")
		}
	}
	return nil
}
func (e *Engine) ensurePodNetwork(record podRecord) error { return e.ensurePodNetworkFacts(record) }

// podNetworkReady 不分配或回收网络；网络生命周期完全属于 Runtime。
func (e *Engine) podNetworkReady(record podRecord) (bool, error) {
	if record.RuntimeNetwork == nil || record.RuntimeDeleted || record.RuntimeNetwork.Mode != runtimeManagedNetworkMode || !validRuntimePodIP(record.RuntimeNetwork.PodIP) {
		return false, nil
	}
	return true, nil
}
func podIPFromRecord(record podRecord) string {
	if record.RuntimeNetwork == nil {
		return ""
	}
	return record.RuntimeNetwork.PodIP
}

// refreshRuntimeNetwork 只接受活实例返回的宿主可达地址，不使用重复的 guest link-local IP。
func (e *Engine) refreshRuntimeNetwork(ctx context.Context, record *podRecord) error {
	if record.RuntimeNetwork == nil {
		return status.Error(codes.FailedPrecondition, "Runtime network projection is missing")
	}
	info, err := e.admin.GetRuntime(ctx, &runtimeapi.SandboxGetRuntimeRequest{NativeSandboxId: record.NativeSandboxID})
	if err != nil {
		return e.mapRuntimeError(err)
	}
	if info.GetNativeSandboxId() != record.NativeSandboxID || info.GetPhase() != runtimeapi.SandboxPhase_RUNNING {
		return status.Error(codes.FailedPrecondition, "Runtime does not expose a live runtime-managed network")
	}
	return e.applyRuntimeNetworkFacts(record, info.GetNetwork()["mode"], info.GetNetwork()["pod_ip"], info.GetNetnsPath())
}

func (e *Engine) applyRuntimeNetworkFacts(record *podRecord, mode, ip, path string) error {
	if mode != runtimeManagedNetworkMode {
		return status.Error(codes.FailedPrecondition, "Runtime does not expose a live runtime-managed network")
	}
	if !validRuntimePodIP(ip) || !filepath.IsAbs(path) {
		return status.Error(codes.FailedPrecondition, "Runtime returned an invalid Pod IP or netns path")
	}
	// 活实例身份改变时拒绝旧地址，避免 slot 复用误路由。
	if previous := record.RuntimeNetwork; previous != nil {
		if previous.PodIP == ip && previous.NetNSPath == path {
			return e.ensurePodNetworkFacts(*record)
		}
		if previous.PodIP != "" {
			return status.Error(codes.FailedPrecondition, "Runtime network identity changed")
		}
	}
	candidate := *record
	candidate.RuntimeNetwork = &runtimeNetworkRecord{Mode: runtimeManagedNetworkMode, PodIP: ip, NetNSPath: path}
	if err := e.ensurePodNetworkFacts(candidate); err != nil {
		return err
	}
	record.RuntimeNetwork = candidate.RuntimeNetwork
	return nil
}
func (e *Engine) ensurePodNetworkFacts(record podRecord) error {
	ready, err := e.podNetworkReady(record)
	if err != nil || !ready {
		return status.Errorf(codes.FailedPrecondition, "Runtime network is unavailable: %v", err)
	}
	return nil
}
func validRuntimePodIP(value string) bool {
	ip := net.ParseIP(value)
	return ip != nil && ip.To4() != nil && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() && !ip.IsLoopback()
}

// currentPodNetworkReady 核对活实例归属，不能把被复用的原生 slot 当成旧网络。
func (e *Engine) currentPodNetworkReady(ctx context.Context, record *podRecord) (bool, error) {
	if record.RuntimeNetwork != nil {
		if record.RuntimeDeleted {
			return false, nil
		}
		if err := e.refreshRuntimeNetwork(ctx, record); err != nil {
			if status.Code(err) == codes.FailedPrecondition || status.Code(err) == codes.NotFound {
				return false, nil
			}
			return false, err
		}
	}
	return e.podNetworkReady(*record)
}

// ExecSync 不提供 CRI 命令执行；业务命令统一通过 SDK 调用。
func (e *Engine) ExecSync(context.Context, *runtime.ExecSyncRequest) (*runtime.ExecSyncResponse, error) {
	return nil, unimplemented("ExecSync; use the AgentENV SDK")
}

// Exec 不提供 CRI 命令执行；业务命令统一通过 SDK 调用。
func (e *Engine) Exec(context.Context, *runtime.ExecRequest) (*runtime.ExecResponse, error) {
	return nil, unimplemented("Exec; use the AgentENV SDK")
}

// Attach 不提供 CRI 命令执行；业务命令统一通过 SDK 调用。
func (e *Engine) Attach(context.Context, *runtime.AttachRequest) (*runtime.AttachResponse, error) {
	return nil, unimplemented("Attach; use the AgentENV SDK")
}

// PortForward 不代理业务流量，直接使用 AgentENV SDK/proxy。
func (e *Engine) PortForward(context.Context, *runtime.PortForwardRequest) (*runtime.PortForwardResponse, error) {
	return nil, unimplemented("PortForward; use the AgentENV SDK or proxy")
}
