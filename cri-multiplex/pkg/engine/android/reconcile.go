package android

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/engine/util"
)

// Reconcile 把 android 后端的运行态与持久态对齐：运行时、路由、state/artifacts 孤儿、
// 进程组孤儿与 netns 孤儿。
func (e *Engine) Reconcile(ctx context.Context, opts engine.ReconcileOptions) error {
	if e == nil {
		return nil
	}
	var errs []error
	if err := e.reconcileRuntimeState(ctx, opts); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileRouteTable(); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileOwnedDirectories(opts); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileOrphanProcesses(ctx, opts); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileOrphanNetNS(opts); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// reconcileRuntimeState 回收"已停止/已删除/进程已消失"的 android sandbox。
func (e *Engine) reconcileRuntimeState(ctx context.Context, opts engine.ReconcileOptions) error {
	if e.stateStore == nil {
		return nil
	}
	states, err := e.loadPods()
	if err != nil {
		return err
	}

	var errs []error
	for _, state := range states {
		if !pastGrace(state.UpdatedAt, opts.GracePeriod, e.currentTime()) {
			continue
		}
		missingProcess := (state.State == androidSandboxRunning || state.State == androidSandboxVMStarting ||
			state.State == androidSandboxUnknown) && !androidProcessAlive(state.LaunchPID, state.LaunchPGID)
		if state.State != androidSandboxRemoved && state.State != androidSandboxStopped && !missingProcess {
			continue
		}
		if err := e.CleanupSandbox(ctx, state.SandboxID, "missing-android-process"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reconcileRouteTable 只修复 android 自己的路由，绝不触碰其它后端。
func (e *Engine) reconcileRouteTable() error {
	if e.stateStore == nil {
		return nil
	}
	routes, err := e.stateStore.LoadRoutes()
	if err != nil {
		return err
	}
	pods, err := e.loadPods()
	if err != nil {
		return err
	}

	wanted := make(map[string]engine.RouteRecord)
	for _, pod := range pods {
		if pod.SandboxID == "" || pod.State == androidSandboxRemoved {
			continue
		}
		wanted["pod\x00"+pod.SandboxID] = engine.RouteRecord{Kind: "pod", ID: pod.SandboxID, Engine: engine.EngineTypeAndroid}
		if pod.ContainerID != "" {
			key := "container\x00" + pod.ContainerID
			wanted[key] = engine.RouteRecord{
				Kind:      "container",
				ID:        pod.ContainerID,
				Engine:    engine.EngineTypeAndroid,
				SandboxID: pod.SandboxID,
			}
		}
	}

	present := make(map[string]bool, len(wanted))
	var errs []error
	for _, route := range routes {
		if route.Engine != engine.EngineTypeAndroid {
			continue
		}
		key := route.Kind + "\x00" + route.ID
		if _, ok := wanted[key]; !ok {
			log.Printf("[Engine] pruning orphan route kind=%s id=%s", route.Kind, route.ID)
			if err := e.stateStore.DeleteRoute(route.Kind, route.ID); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		present[key] = true
	}
	for key, rec := range wanted {
		if present[key] {
			continue
		}
		if err := e.stateStore.SaveRoute(rec); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reconcileOwnedDirectories 回收带 cri-multiplex owner 标记、且对应 sandbox 已消失的 workdir 与 artifacts。
func (e *Engine) reconcileOwnedDirectories(opts engine.ReconcileOptions) error {
	if e.cfg.StateDir == "" {
		return nil
	}
	active := map[string]bool{}
	if e.stateStore != nil {
		states, err := e.loadPods()
		if err != nil {
			return err
		}
		for _, state := range states {
			active[state.SandboxID] = true
		}
	}

	var errs []error
	entries, err := os.ReadDir(e.cfg.StateDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(e.cfg.StateDir, entry.Name())
		owner, ownerErr := util.ReadResourceOwner(path)
		if ownerErr != nil {
			if errors.Is(ownerErr, util.ErrOwnershipUnknown) {
				log.Printf("[Engine] skip unknown owner path=%s", path)
				continue
			}
			errs = append(errs, ownerErr)
			continue
		}
		if owner.Runtime != string(engine.EngineTypeAndroid) || active[owner.SandboxID] || e.isPendingSandbox(owner.SandboxID) {
			continue
		}
		if opts.DryRun {
			log.Printf("[Engine] dry-run orphan workdir path=%s", path)
			continue
		}
		if err := removeOwnedAndroidPath(path, owner, e.cfg, false, false); err != nil {
			errs = append(errs, err)
		}
	}
	if artifactsErr := e.reconcileOwnedArtifacts(active, opts); artifactsErr != nil {
		errs = append(errs, artifactsErr)
	}
	return errors.Join(errs...)
}

func (e *Engine) reconcileOwnedArtifacts(active map[string]bool, opts engine.ReconcileOptions) error {
	root := filepath.Clean(e.cfg.ArtifactsDir)
	parent := filepath.Dir(root)
	prefix := filepath.Base(root) + "-"
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}

	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		path := filepath.Join(parent, entry.Name())
		owner, ownerErr := util.ReadResourceOwner(path)
		if ownerErr != nil {
			if errors.Is(ownerErr, util.ErrOwnershipUnknown) {
				log.Printf("[Engine] skip unknown owner path=%s", path)
				continue
			}
			errs = append(errs, ownerErr)
			continue
		}
		if owner.Runtime != string(engine.EngineTypeAndroid) || active[owner.SandboxID] || e.isPendingSandbox(owner.SandboxID) {
			continue
		}
		if opts.DryRun {
			log.Printf("[Engine] dry-run orphan artifacts path=%s", path)
			continue
		}
		if err := removeOwnedAndroidPath(path, owner, e.cfg, true, false); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reconcileOrphanProcesses 回收 environ 里带 CRI_MULTIPLEX_SANDBOX_ID、但 sandbox 已不在内存的进程组。
func (e *Engine) reconcileOrphanProcesses(ctx context.Context, opts engine.ReconcileOptions) error {
	active := map[string]bool{}
	e.mu.Lock()
	for sandboxID := range e.pods {
		active[sandboxID] = true
	}
	e.mu.Unlock()

	procEntries, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}

	var errs []error
	for _, entry := range procEntries {
		if !entry.IsDir() {
			continue
		}
		environ, readErr := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
		if readErr != nil {
			continue
		}
		sandboxID := ownerEnvValue(environ, "CRI_MULTIPLEX_SANDBOX_ID")
		if sandboxID == "" || active[sandboxID] {
			continue
		}
		var pid int
		if _, scanErr := fmt.Sscanf(entry.Name(), "%d", &pid); scanErr != nil || pid <= 0 {
			continue
		}
		if opts.DryRun {
			log.Printf("[Engine] dry-run orphan process sandbox=%s pid=%d", sandboxID, pid)
			continue
		}
		pgid, pgErr := syscall.Getpgid(pid)
		if pgErr != nil && !errors.Is(pgErr, syscall.ESRCH) {
			errs = append(errs, pgErr)
			continue
		}
		if pgid > 0 {
			if killErr := syscall.Kill(-pgid, syscall.SIGTERM); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
				errs = append(errs, killErr)
			}
		} else if killErr := syscall.Kill(pid, syscall.SIGTERM); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
			errs = append(errs, killErr)
		}
		select {
		case <-ctx.Done():
			return errors.Join(append(errs, ctx.Err())...)
		default:
		}
	}
	return errors.Join(errs...)
}

// reconcileOrphanNetNS 删除没有对应 sandbox 的 android netns，跳过有记录的与 pending 的。
func (e *Engine) reconcileOrphanNetNS(opts engine.ReconcileOptions) error {
	if !e.cfg.CNI.Enabled {
		return nil
	}
	entries, err := os.ReadDir(e.cfg.CNI.NetNSDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	prefix := defaultString(e.cfg.CNI.NetNSPrefix, "android-")
	var orphans []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, prefix) && !e.isPendingNetNS(name) {
			orphans = append(orphans, name)
		}
	}

	// 创建先登记沙箱、后解除 pending，所以记录要在检查 pending 之后读，否则会漏掉恰好在中间建好的沙箱。
	active := map[string]bool{}
	addActive := func(rec *util.CNIRecord) {
		if rec != nil {
			active[rec.NetNSName] = true
			active[filepath.Base(rec.NetNSPath)] = true
		}
	}
	e.mu.Lock()
	for _, rec := range e.pods {
		addActive(rec.CNIRecord)
	}
	e.mu.Unlock()
	if e.stateStore != nil {
		pods, err := e.loadPods()
		if err != nil {
			return err
		}
		for _, pod := range pods {
			addActive(pod.CNIRecord)
		}
	}

	var errs []error
	for _, name := range orphans {
		// 扫描期间旧沙箱可能已经删掉，又在用同一个 netns 名建新的。
		if active[name] || e.isPendingNetNS(name) {
			continue
		}
		if opts.DryRun {
			log.Printf("[Engine] dry-run orphan netns name=%s", name)
			continue
		}
		if err := e.hostOps.DeleteNamedNetNS(name); err != nil && !isCleanupNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CNILeasePending implements engine.CNILeaseHolder. A sandbox is pending from before its CNI ADD until it is
// recorded and persisted.
func (e *Engine) CNILeasePending(containerID string) bool {
	mgr := e.currentCNIManager()
	return mgr != nil && e.isPendingNetNS(mgr.NetNSName(containerID))
}

// CNILeaseOwners implements engine.CNILeaseHolder: the CNI container IDs of the recorded and the persisted sandboxes.
// Recorded sandboxes count as well because a sandbox keeps running when persisting its state fails.
func (e *Engine) CNILeaseOwners() (map[string]bool, error) {
	if e.stateStore == nil {
		return nil, errors.New("android: no state store")
	}
	owners := map[string]bool{}
	e.mu.Lock()
	for _, rec := range e.pods {
		if rec.CNIRecord != nil {
			owners[rec.CNIRecord.SandboxID] = true
		}
	}
	e.mu.Unlock()
	pods, err := e.loadPods()
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		if pod.CNIRecord != nil {
			owners[pod.CNIRecord.SandboxID] = true
		}
	}
	return owners, nil
}

// ReleaseStaleCNILeases implements engine.CNILeaseHolder.
func (e *Engine) ReleaseStaleCNILeases(ctx context.Context, pending func(string) bool, inUse func() (map[string]bool, error), dryRun bool) (int, error) {
	if !e.cfg.CNI.Enabled {
		return 0, nil
	}
	// The manager is created by the first android sandbox, but a restarted process has to release the leases its
	// previous run left behind before any sandbox is created, so create it here when it does not exist yet.
	if err := e.ensureCNIManager(); err != nil {
		log.Printf("[Engine] WARNING: android cni manager unavailable, stale leases not released: %v", err)
		return 0, nil
	}
	mgr := e.currentCNIManager()
	r, ok := mgr.(util.CNILeaseReleaser)
	if !ok {
		log.Printf("[Engine] WARNING: android cni manager %T cannot release stale leases", mgr)
		return 0, nil
	}
	return r.ReleaseStaleLeases(ctx, pending, inUse, dryRun)
}

// currentCNIManager returns the lazily created CNI manager; it is set under e.mu by ensureCNIManager.
func (e *Engine) currentCNIManager() util.CNINetworkManager {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cniManager
}

func pastGrace(updatedAt time.Time, grace time.Duration, now time.Time) bool {
	return updatedAt.IsZero() || !updatedAt.Add(grace).After(now)
}

func (e *Engine) currentTime() time.Time {
	if e.now == nil {
		return time.Now()
	}
	return e.now()
}

func ownerEnvValue(environ []byte, key string) string {
	prefix := key + "="
	for _, item := range strings.Split(string(environ), "\x00") {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}
