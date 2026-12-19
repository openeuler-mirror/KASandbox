package e2b

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/orchestrator"
)

const defaultAdminOpTimeout = 300 * time.Second

func runtimeStateString(s e2bState) string {
	switch s {
	case stateRunning:
		return "Running"
	case stateStopped:
		return "Stopped"
	case statePaused:
		return "Paused"
	case stateRemoved:
		return "Removed"
	default:
		return "Unknown"
	}
}

// tryLockSandbox 获取 sandbox 级 operation lock（TryLock 语义，拿不到立即返回 false）
func (e *Engine) tryLockSandbox(criSandboxID string) (*sync.Mutex, bool) {
	m, _ := e.opLocks.LoadOrStore(criSandboxID, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	return mu, mu.TryLock()
}

// lockSandbox 阻塞式获取 sandbox 级 operation lock：等待正在进行的
// Pause/Checkpoint（或上一次 Delete）结束后拿锁，锁等待随 ctx 取消。
// 与 tryLockSandbox 操作的是同一把锁，保证与 AdminPause/AdminCheckpoint 互斥。
func (e *Engine) lockSandbox(ctx context.Context, criSandboxID string) (*sync.Mutex, error) {
	m, _ := e.opLocks.LoadOrStore(criSandboxID, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	if mu.TryLock() {
		return mu, nil
	}
	acquired := make(chan struct{})
	go func() {
		mu.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		return mu, nil
	case <-ctx.Done():
		// 等待 goroutine 最终仍会拿到锁，善后 goroutine 负责立即释放，避免锁泄漏。
		go func() {
			<-acquired
			mu.Unlock()
		}()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, status.Errorf(codes.DeadlineExceeded, "timed out waiting for sandbox %s operation lock", criSandboxID)
		}
		return nil, status.Errorf(codes.Canceled, "canceled while waiting for sandbox %s operation lock", criSandboxID)
	}
}

func (e *Engine) lookupOperation(operationID string) (E2BOperation, bool) {
	if e.stateStore == nil || operationID == "" {
		return E2BOperation{}, false
	}
	ops, err := e.loadOperations()
	if err != nil {
		log.Printf("[GrpcE2BEngine] WARNING: load e2b operations failed: %v", err)
		return E2BOperation{}, false
	}
	op, ok := ops[operationID]
	return op, ok
}

func (e *Engine) saveOperation(op E2BOperation) {
	if e.stateStore == nil {
		return
	}
	if err := e.persistOperation(op); err != nil {
		log.Printf("[GrpcE2BEngine] WARNING: persist e2b operation %s failed: %v", op.OperationID, err)
	}
}

// validateAdminOpTarget 校验 Pod 存在、双向索引一致、team ownership。
// admin.sock 仅节点本地可达，"Pod 在本节点"由 tracker 命中天然保证。
func (e *Engine) validateAdminOpTarget(op E2BOperation) (*podInfo, error) {
	pod, ok := e.tracker.Get(op.CRISandboxID)
	if !ok || e.tracker.State(pod) == stateRemoved {
		return nil, status.Errorf(codes.NotFound, "sandbox %s not found on this node", op.CRISandboxID)
	}
	if pod.e2bSandboxID != op.E2BSandboxID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"e2b sandbox id mismatch: pod %s has %q, request has %q", op.CRISandboxID, pod.e2bSandboxID, op.E2BSandboxID)
	}
	if back, ok := e.tracker.GetByE2B(op.E2BSandboxID); !ok || back.sandboxID != op.CRISandboxID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"e2b/cri sandbox index inconsistent for %s / %s", op.CRISandboxID, op.E2BSandboxID)
	}
	if pod.teamID != op.TeamID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"team mismatch: pod %s belongs to team %q, request has %q", op.CRISandboxID, pod.teamID, op.TeamID)
	}
	if st := e.tracker.State(pod); st != stateRunning {
		return nil, status.Errorf(codes.FailedPrecondition,
			"sandbox %s state %s does not allow the operation", op.CRISandboxID, runtimeStateString(st))
	}
	return pod, nil
}

// operationReuseError 校验 operation_id 没有被其它动作或其它沙箱占用。
// 幂等键的作用域是 (动作, 沙箱)，不能只按 operation_id 复用终态：否则把 Pause
// 的 op 拿去调 Checkpoint 会直接返回“成功”，调用方会误以为检查点已执行。
// 旧版本落盘的记录可能没有 Action（legacy），此时保持原有幂等语义。
func operationReuseError(req, rec E2BOperation) error {
	if rec.Action != "" && req.Action != "" && rec.Action != req.Action {
		return status.Errorf(codes.FailedPrecondition,
			"operation %s was recorded for action %s, cannot be reused for %s",
			req.OperationID, rec.Action, req.Action)
	}
	if rec.CRISandboxID != "" && req.CRISandboxID != "" && rec.CRISandboxID != req.CRISandboxID {
		return status.Errorf(codes.FailedPrecondition,
			"operation %s belongs to sandbox %s, not %s",
			req.OperationID, rec.CRISandboxID, req.CRISandboxID)
	}
	if rec.E2BSandboxID != "" && req.E2BSandboxID != "" && rec.E2BSandboxID != req.E2BSandboxID {
		return status.Errorf(codes.FailedPrecondition,
			"operation %s belongs to e2b sandbox %s, not %s",
			req.OperationID, rec.E2BSandboxID, req.E2BSandboxID)
	}
	// Failed 记录允许用修正后的 template/build 重试：调用方可能先用错误的
	// 参数（例如源 build）触发拒绝，再换 API 预分配的 snapshot build 重试。
	// 此时只保留 action/sandbox 归属校验，不锁定失败记录的 template/build；
	// Succeeded/Running 仍需锁定，避免“旧 op + 新 build”被复用时假成功。
	if rec.State != OperationStateFailed {
		if rec.TemplateID != "" && req.TemplateID != "" && rec.TemplateID != req.TemplateID {
			return status.Errorf(codes.FailedPrecondition,
				"operation %s was recorded for template %s, cannot be reused for template %s",
				req.OperationID, rec.TemplateID, req.TemplateID)
		}
		if rec.BuildID != "" && req.BuildID != "" && rec.BuildID != req.BuildID {
			return status.Errorf(codes.FailedPrecondition,
				"operation %s was recorded for build %s, cannot be reused for build %s",
				req.OperationID, rec.BuildID, req.BuildID)
		}
	}
	return nil
}

// validateSnapshotDestination 拒绝把沙箱的源 build 作为 Pause/Checkpoint 的落盘目标。
// 请求里的 build_id 必须是 API 预分配的新快照 build；使用源 build 会让
// orchestrator 把增量快照写进模板构建目录，覆盖模板的完整快照。
//
// 这里只硬性拒绝 build_id：从快照恢复的沙箱再次 pause 时，API 可能复用同一个
// snapshot template，但 build 一定是新的，所以 template_id 相等不能作为拒绝条件。
func validateSnapshotDestination(pod *podInfo, op E2BOperation) error {
	if pod.buildID == "" {
		return status.Errorf(codes.FailedPrecondition,
			"%s cannot verify the snapshot destination: sandbox %s has no recorded source build",
			op.Action, pod.sandboxID)
	}
	if op.BuildID == pod.buildID {
		return status.Errorf(codes.FailedPrecondition,
			"%s build_id %s is the sandbox's source build; an API-preallocated snapshot build is required",
			op.Action, op.BuildID)
	}
	return nil
}

// validateSucceededOperation 校验幂等命中时记录里的 build 仍然可信。
// 旧版本可能把源 build 记成 Succeeded；这种记录不能再返回成功。
func (e *Engine) validateSucceededOperation(op, rec E2BOperation) error {
	pod, ok := e.tracker.Get(op.CRISandboxID)
	if !ok || e.tracker.State(pod) == stateRemoved {
		return status.Errorf(codes.FailedPrecondition,
			"sandbox %s is gone; cannot confirm the recorded %s", op.CRISandboxID, op.Action)
	}
	if pod.buildID == "" {
		return status.Errorf(codes.FailedPrecondition,
			"recorded %s for sandbox %s cannot be confirmed: sandbox has no recorded source build",
			op.Action, op.CRISandboxID)
	}
	if rec.BuildID == "" {
		return status.Errorf(codes.FailedPrecondition,
			"recorded %s for sandbox %s has no snapshot build id; cannot confirm",
			op.Action, op.CRISandboxID)
	}
	if rec.BuildID == pod.buildID {
		return status.Errorf(codes.FailedPrecondition,
			"recorded %s for sandbox %s used source build %q; refusing to report success",
			op.Action, op.CRISandboxID, rec.BuildID)
	}
	return nil
}

// beginAdminOperation 做 operation_id 幂等检查、sandbox 锁、写入 Running 记录。
// 返回 (lock, startedAt, done)；done 为 nil 表示命中幂等/冲突，直接按返回错误处理。
func (e *Engine) beginAdminOperation(op E2BOperation) (*sync.Mutex, E2BOperation, error) {
	if op.OperationID == "" || op.CRISandboxID == "" || op.E2BSandboxID == "" {
		return nil, op, status.Error(codes.InvalidArgument, "operation_id, cri_sandbox_id and e2b_sandbox_id are required")
	}
	if rec, ok := e.lookupOperation(op.OperationID); ok {
		if err := operationReuseError(op, rec); err != nil {
			return nil, op, err
		}
		switch rec.State {
		case OperationStateSucceeded:
			return nil, rec, errOperationAlreadySucceeded
		case OperationStateRunning, legacyOperationStatePending:
			return nil, rec, status.Errorf(codes.Aborted, "operation %s is already %s", op.OperationID, rec.State)
		}
		// Failed：允许重试，覆盖记录重新开始
	}
	mu, locked := e.tryLockSandbox(op.CRISandboxID)
	if !locked {
		return nil, op, status.Errorf(codes.Aborted, "sandbox %s has a conflicting operation in progress", op.CRISandboxID)
	}
	op.State = OperationStateRunning
	op.Error = ""
	op.StartedAt = time.Now()
	op.FinishedAt = time.Time{}
	e.saveOperation(op)
	return mu, op, nil
}

var errOperationAlreadySucceeded = errors.New("operation already succeeded")

// finishAdminOperation 写回 Succeeded/Failed 终态并释放 sandbox 锁。
func (e *Engine) finishAdminOperation(mu *sync.Mutex, op E2BOperation, opErr error) E2BOperation {
	op.FinishedAt = time.Now()
	if opErr != nil {
		op.State = OperationStateFailed
		op.Error = opErr.Error()
	} else {
		op.State = OperationStateSucceeded
		op.Error = ""
	}
	e.saveOperation(op)
	mu.Unlock()
	return op
}

func adminOpContext(ctx context.Context, timeoutSeconds uint64) (context.Context, context.CancelFunc) {
	timeout := defaultAdminOpTimeout
	if timeoutSeconds > 0 {
		timeout = time.Duration(timeoutSeconds) * time.Second
	}
	return context.WithTimeout(ctx, timeout)
}

// mapAdminOpError 把 orchestrator 调用错误映射为 admin 错误码。
func mapAdminOpError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return status.Errorf(codes.DeadlineExceeded, "operation timed out: %v", err)
	}
	return status.Errorf(codes.Internal, "orchestrator call failed: %v", err)
}

// AdminPause 为指定 E2B sandbox 执行 Pause：调 orchestrator Pause 拍快照并等待
// 持久化，成功后本地状态置为 Paused。相同 operation_id 重试直接返回已有结果。
func (e *Engine) AdminPause(ctx context.Context, op E2BOperation, timeoutSeconds uint64) (time.Time, time.Time, error) {
	op.Action = "Pause"
	if op.TemplateID == "" || op.BuildID == "" {
		return time.Time{}, time.Time{}, status.Error(codes.InvalidArgument, "template_id and build_id are required")
	}
	mu, rec, err := e.beginAdminOperation(op)
	if err != nil {
		if errors.Is(err, errOperationAlreadySucceeded) {
			if checkErr := e.validateSucceededOperation(op, rec); checkErr != nil {
				return rec.StartedAt, rec.FinishedAt, checkErr
			}
			return rec.StartedAt, rec.FinishedAt, nil
		}
		return time.Time{}, time.Time{}, err
	}

	pod, err := e.validateAdminOpTarget(op)
	if err != nil {
		rec = e.finishAdminOperation(mu, rec, err)
		return rec.StartedAt, rec.FinishedAt, err
	}
	if err := validateSnapshotDestination(pod, op); err != nil {
		rec = e.finishAdminOperation(mu, rec, err)
		return rec.StartedAt, rec.FinishedAt, err
	}

	opCtx, cancel := adminOpContext(ctx, timeoutSeconds)
	defer cancel()
	_, callErr := e.client.Pause(opCtx, &orchestrator.SandboxPauseRequest{
		SandboxId:  pod.envdSandboxID(),
		TemplateId: op.TemplateID,
		BuildId:    op.BuildID,
	})
	if callErr != nil {
		mapped := mapAdminOpError(opCtx, callErr)
		rec = e.finishAdminOperation(mu, rec, mapped)
		return rec.StartedAt, rec.FinishedAt, mapped
	}

	e.tracker.SetState(pod, statePaused)
	e.persistPodState(pod)
	rec = e.finishAdminOperation(mu, rec, nil)
	log.Printf("[GrpcE2BEngine] AdminPause succeeded: cri_id=%s e2b_id=%s operation=%s", op.CRISandboxID, op.E2BSandboxID, op.OperationID)
	return rec.StartedAt, rec.FinishedAt, nil
}

// AdminCheckpoint 为指定 E2B sandbox 执行 Checkpoint：拍快照、等待持久化、VM
// 原地恢复继续运行（orchestrator Checkpoint RPC 返回即视为已 resume）。
// 成功后 pod 保持 Running。
func (e *Engine) AdminCheckpoint(ctx context.Context, op E2BOperation, timeoutSeconds uint64) (bool, time.Time, time.Time, error) {
	op.Action = "Checkpoint"
	if op.BuildID == "" {
		return false, time.Time{}, time.Time{}, status.Error(codes.InvalidArgument, "build_id is required")
	}
	mu, rec, err := e.beginAdminOperation(op)
	if err != nil {
		if errors.Is(err, errOperationAlreadySucceeded) {
			if checkErr := e.validateSucceededOperation(op, rec); checkErr != nil {
				return false, rec.StartedAt, rec.FinishedAt, checkErr
			}
			return true, rec.StartedAt, rec.FinishedAt, nil
		}
		return false, time.Time{}, time.Time{}, err
	}

	pod, err := e.validateAdminOpTarget(op)
	if err != nil {
		rec = e.finishAdminOperation(mu, rec, err)
		return false, rec.StartedAt, rec.FinishedAt, err
	}
	if err := validateSnapshotDestination(pod, op); err != nil {
		rec = e.finishAdminOperation(mu, rec, err)
		return false, rec.StartedAt, rec.FinishedAt, err
	}

	opCtx, cancel := adminOpContext(ctx, timeoutSeconds)
	defer cancel()
	_, callErr := e.client.Checkpoint(opCtx, &orchestrator.SandboxCheckpointRequest{
		SandboxId: pod.envdSandboxID(),
		BuildId:   op.BuildID,
	})
	if callErr != nil {
		mapped := mapAdminOpError(opCtx, callErr)
		rec = e.finishAdminOperation(mu, rec, mapped)
		return false, rec.StartedAt, rec.FinishedAt, mapped
	}

	rec = e.finishAdminOperation(mu, rec, nil)
	log.Printf("[GrpcE2BEngine] AdminCheckpoint succeeded: cri_id=%s e2b_id=%s operation=%s", op.CRISandboxID, op.E2BSandboxID, op.OperationID)
	return true, rec.StartedAt, rec.FinishedAt, nil
}

// AdminGetRuntime 返回节点运行事实；active operations = op store 中该 CRI ID
// 且 State 为 Running 的记录。
func (e *Engine) AdminGetRuntime(criID, e2bID string) (*RuntimeInfo, []E2BOperation, error) {
	if criID == "" && e2bID == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "cri_sandbox_id or e2b_sandbox_id is required")
	}
	var pod *podInfo
	var ok bool
	if criID != "" {
		pod, ok = e.tracker.Get(criID)
	} else {
		pod, ok = e.tracker.GetByE2B(e2bID)
	}
	if !ok || e.tracker.State(pod) == stateRemoved {
		return nil, nil, status.Errorf(codes.NotFound, "sandbox (cri_id=%q e2b_id=%q) not found on this node", criID, e2bID)
	}

	info := &RuntimeInfo{
		CRISandboxID: pod.sandboxID,
		E2BSandboxID: pod.e2bSandboxID,
		TeamID:       pod.teamID,
		PodName:      pod.name,
		PodNamespace: pod.namespace,
		PodUID:       pod.podUID,
		NodeName:     pod.nodeName,
		TemplateID:   pod.templateID,
		BuildID:      pod.buildID,
		ExecutionID:  pod.executionID,
		RuntimeState: runtimeStateString(e.tracker.State(pod)),
	}
	if pod.cniRecord != nil {
		info.CNIEnabled = true
		info.NetNSPath = pod.cniRecord.NetNSPath
		info.IfName = pod.cniRecord.IfName
		info.PodIP = pod.cniRecord.PodIP
		info.Gateway = pod.cniRecord.Gateway
		info.DNS = append([]string(nil), pod.cniRecord.DNS...)
	}
	for _, mapping := range pod.portMappings {
		info.HostPorts = append(info.HostPorts, engine.HostPortMapping{HostPort: mapping.HostPort, SandboxPort: mapping.SandboxPort})
	}

	var active []E2BOperation
	if e.stateStore != nil {
		ops, err := e.loadOperations()
		if err != nil {
			log.Printf("[GrpcE2BEngine] WARNING: load e2b operations failed: %v", err)
		}
		for _, op := range ops {
			if op.CRISandboxID == pod.sandboxID && op.State == OperationStateRunning {
				active = append(active, op)
			}
		}
	}
	return info, active, nil
}
