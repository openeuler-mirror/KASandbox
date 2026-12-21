package engine

import (
	"context"
	"time"

	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// PodSandboxRouteCreator 是后端可选能力。返回值表示路由是否已随此次创建持久化。
type PodSandboxRouteCreator interface {
	RunPodSandboxWithRoute(context.Context, *runtime.RunPodSandboxRequest, *RouteTable) (*runtime.RunPodSandboxResponse, bool, error)
}

// Cleaner 是后端可选能力：按 sandbox 维度回收资源，必须幂等（资源不存在返回 nil）。
type Cleaner interface {
	CleanupSandbox(ctx context.Context, sandboxID, reason string) error
}

// ReconcileOptions 由 CleanupManager 统一下发，避免同一份策略在多个 Config 里各存一份。
type ReconcileOptions struct {
	GracePeriod time.Duration
	DryRun      bool
}

// Reconciler 是后端可选能力：把运行态与持久态对齐（对账）。
type Reconciler interface {
	Reconcile(ctx context.Context, opts ReconcileOptions) error
}

// CNILeaseHolder is an optional backend capability for backends that take addresses from the CNI network of
// cri-multiplex (host-local IPAM). The backends share that network's lease directory, so CleanupManager reconciles
// the leases of all holders together, before the backends' own Reconcile removes orphan netns without a CNI DEL.
type CNILeaseHolder interface {
	// CNILeasePending reports whether containerID belongs to a sandbox being created: its lease can exist before
	// the sandbox is tracked or persisted.
	CNILeasePending(containerID string) bool
	// CNILeaseOwners returns the container IDs whose leases the backend uses, from its tracked and persisted sandboxes.
	CNILeaseOwners() (map[string]bool, error)
	// ReleaseStaleCNILeases runs a CNI DEL for every lease of the backend's network whose owner is neither pending
	// nor in use, and returns how many leases it released. It does nothing when the backend's CNI is disabled.
	ReleaseStaleCNILeases(ctx context.Context, pending func(string) bool, inUse func() (map[string]bool, error), dryRun bool) (int, error)
}

// StateRestorer 是后端可选能力：从持久化状态恢复内存态（含路由派生）。
type StateRestorer interface {
	RestoreState(ctx context.Context) error
}

// HealthChecker 是后端可选能力：健康检查结果只用于日志，不影响 CRI Status 的 readiness。
type HealthChecker interface {
	Health(ctx context.Context) error
}

// CleanupScheduler 由 CleanupManager 实现，注入 Mux 以便路由持久化失败时排入清理。
type CleanupScheduler interface {
	Schedule(ctx context.Context, backend EngineType, sandboxID, resourceType, reason string) CleanupResult
}
