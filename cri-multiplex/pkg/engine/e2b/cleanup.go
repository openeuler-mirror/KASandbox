package e2b

import (
	"context"
	"errors"
	"log"

	"github.com/cri-multiplex/pkg/engine/util"
	"github.com/cri-multiplex/pkg/orchestrator"
)

func (e *Engine) cleanupSandboxResources(ctx context.Context, sandboxID string) error {
	pod, ok := e.tracker.Get(sandboxID)
	if !ok && e.stateStore != nil {
		states, err := e.loadPods()
		if err != nil {
			return err
		}
		for _, state := range states {
			if state.SandboxID == sandboxID {
				pod = podInfoFromPersistedState(state)
				ok = true
				break
			}
		}
	}
	if !ok {
		return e.deleteE2BStateAndRoutes(sandboxID, sandboxID+"-c")
	}

	var errs []error
	if pod.hostIP != "" {
		mappings := append([]util.PortMapping(nil), pod.portMappings...)
		if len(mappings) == 0 && pod.hostPort > 0 {
			mappings = []util.PortMapping{{HostPort: pod.hostPort, SandboxPort: envdSandboxPort}}
		}
		for _, mapping := range mappings {
			collectCleanupError(&errs, "hostport", e.hostPortOps.Cleanup(e.nodeIP, mapping.HostPort, pod.hostIP, mapping.SandboxPort))
		}
	}
	if unlock, err := e.lockE2BSandboxID(ctx, pod.envdSandboxID()); err != nil {
		collectCleanupError(&errs, "e2b sandbox id lock", err)
	} else {
		if owner, taken := e.e2bSandboxTakenOver(pod); taken {
			log.Printf("[GrpcE2BEngine] cleanup sandbox %s: orchestrator delete skipped, e2b_id=%s now belongs to cri_id=%s", sandboxID, pod.e2bSandboxID, owner)
		} else if err := e.ensureConn(); err != nil {
			collectCleanupError(&errs, "orchestrator connection", err)
		} else {
			_, err := e.client.Delete(ctx, &orchestrator.SandboxDeleteRequest{SandboxId: pod.envdSandboxID()})
			collectCleanupError(&errs, "orchestrator delete", err)
		}
		unlock()
	}
	if pod.cniRecord != nil && e.cniManager != nil {
		collectCleanupError(&errs, "cni del", e.cniManager.Del(ctx, pod.cniRecord, pod.toPodSandboxConfig()))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	ports := make([]int, 0, len(pod.portMappings))
	for _, mapping := range pod.portMappings {
		ports = append(ports, mapping.SandboxPort)
	}
	if len(ports) == 0 && pod.hostPort > 0 {
		ports = append(ports, envdSandboxPort)
	}
	e.hostPortManager.ReleasePorts(sandboxID, ports)
	containerID := sandboxID + "-c"
	if pod.containerName == "" {
		containerID = ""
	}
	if err := e.deleteE2BStateAndRoutes(sandboxID, containerID); err != nil {
		return err
	}
	e.tracker.Delete(sandboxID)
	return nil
}

// e2bIDLockPrefix 让 e2b sandbox ID 的锁与 CRI sandbox ID 的操作锁共用 opLocks 而互不冲突。
const e2bIDLockPrefix = "e2b-id/"

// lockE2BSandboxID 串行化同一个 e2b sandbox ID 上的创建与删除，返回解锁函数。操作锁按 CRI
// sandbox ID 加锁，管不住共用一个 e2b sandbox ID 的源 Pod 与 Resume Pod：没有这把锁，源 Pod
// 通过归属检查之后、Delete 到达 orchestrator 之前，Resume Pod 可能已经建好。创建全程持锁，
// 所以删除一方拿到锁时创建已有结果，锁内判断的归属在 Delete 期间不会再变。
// 加锁顺序固定为先 CRI sandbox ID 的操作锁、后本锁。
func (e *Engine) lockE2BSandboxID(ctx context.Context, e2bSandboxID string) (func(), error) {
	if e2bSandboxID == "" {
		return func() {}, nil
	}
	mu, err := e.lockSandbox(ctx, e2bIDLockPrefix+e2bSandboxID)
	if err != nil {
		return nil, err
	}
	return mu.Unlock, nil
}

// e2bSandboxTakenOver 报告 pod 的 e2b sandbox ID 是否已归另一个 CRI sandbox 持有，并返回持有者。
// Pause 之后可以用同一个 e2b sandbox ID 建 Resume Pod，而源 Pod 的 Stop/Remove 可能晚于它到达；
// 这时 orchestrator 里这个 ID 的沙箱属于 Resume Pod，源 Pod 的清理不能再按 ID 删除它。
// 调用方须持有 lockE2BSandboxID 的锁。
func (e *Engine) e2bSandboxTakenOver(pod *podInfo) (string, bool) {
	if pod == nil || pod.e2bSandboxID == "" {
		return "", false
	}
	owner, ok := e.tracker.E2BOwner(pod.e2bSandboxID)
	if !ok || owner == pod.sandboxID {
		return "", false
	}
	return owner, true
}

func (e *Engine) deleteE2BStateAndRoutes(sandboxID, containerID string) error {
	if e.stateStore == nil {
		e.tracker.Delete(sandboxID)
		return nil
	}
	var errs []error
	collectCleanupError(&errs, "pod route", e.stateStore.DeleteRoute("pod", sandboxID))
	if containerID != "" {
		collectCleanupError(&errs, "container route", e.stateStore.DeleteRoute("container", containerID))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return e.deletePod(sandboxID)
}
