package cube

import (
	"context"
	"errors"
	"log"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cri-multiplex/pkg/engine"
)

// Reconcile reclaims Cubelet sandboxes that have no local CRI record so they
// cannot become permanent orphans after state loss (KASandbox #71).
func (e *Engine) Reconcile(ctx context.Context, opts engine.ReconcileOptions) error {
	if e == nil || !e.cfg.Enabled || e.client == nil {
		return nil
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	listed, err := e.client.List(listCtx)
	if err != nil {
		log.Printf("[CubeEngine] reconcile list skipped: %v", err)
		return nil
	}

	known := e.knownCubeletIDs()
	now := time.Now()
	var (
		errs    []error
		reclaim []string
	)

	e.orphanMu.Lock()
	for id := range e.orphanSeen {
		if known[id] {
			delete(e.orphanSeen, id)
		}
	}
	for _, item := range listed {
		id := item.ID
		if id == "" || known[id] {
			continue
		}
		first, ok := e.orphanSeen[id]
		if !ok {
			e.orphanSeen[id] = now
			continue
		}
		if opts.GracePeriod > 0 && now.Sub(first) < opts.GracePeriod {
			continue
		}
		reclaim = append(reclaim, id)
	}
	e.orphanMu.Unlock()

	for _, id := range reclaim {
		if opts.DryRun {
			log.Printf("[CubeEngine] dry-run orphan cubelet sandbox=%s", id)
			continue
		}
		log.Printf("[CubeEngine] reclaiming orphan cubelet sandbox=%s", id)
		if err := e.destroyCubeletSandbox(ctx, id, "reconcile-orphan"); err != nil {
			errs = append(errs, err)
		}
	}
	if err := e.reconcileMissingNatives(ctx, listed, now, opts); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// reconcileMissingNatives marks a running CRI record NOTREADY once a successful
// Cubelet List has omitted its native sandbox for GracePeriod. List errors never
// reach here, so a down Cubelet cannot flip every pod. The record stays stopped
// so the next RunPodSandbox cold-creates; this path does not Destroy, because
// the native is already absent and a second List confirms that before the write.
func (e *Engine) reconcileMissingNatives(ctx context.Context, listed []listedSandbox, now time.Time, opts engine.ReconcileOptions) error {
	live := make(map[string]bool, len(listed))
	paused := make(map[string]bool, len(listed))
	for _, item := range listed {
		if item.ID == "" {
			continue
		}
		if item.Paused {
			// Same convergence as RestoreState: a paused native is not a
			// missing one, and a running CRI record must not stay READY.
			paused[item.ID] = true
			continue
		}
		live[item.ID] = true
	}

	type candidate struct {
		cri     string
		sandbox string
	}
	e.mu.Lock()
	running := make([]candidate, 0)
	runningIDs := make(map[string]bool, len(e.pods))
	for id, pod := range e.pods {
		if pod == nil || pod.State != podRunning || pod.SandboxID == "" {
			continue
		}
		running = append(running, candidate{cri: id, sandbox: pod.SandboxID})
		runningIDs[id] = true
	}
	e.mu.Unlock()

	var (
		due     []string
		toPause []string
	)
	e.orphanMu.Lock()
	for id := range e.missingSince {
		if !runningIDs[id] {
			delete(e.missingSince, id)
		}
	}
	for _, pod := range running {
		if paused[pod.sandbox] || live[pod.sandbox] {
			delete(e.missingSince, pod.cri)
			if paused[pod.sandbox] && !opts.DryRun {
				toPause = append(toPause, pod.cri)
			}
			continue
		}
		mark, seen := e.missingSince[pod.cri]
		if !seen || mark.sandbox != pod.sandbox {
			e.missingSince[pod.cri] = missingWatch{sandbox: pod.sandbox, at: now}
			log.Printf("[CubeEngine] native sandbox missing cri=%s sandbox=%s; waiting grace", pod.cri, pod.sandbox)
			// Match orphan reclaim: the first observation never acts, even
			// when GracePeriod is zero. The next successful List decides.
			continue
		}
		if opts.GracePeriod > 0 && now.Sub(mark.at) < opts.GracePeriod {
			continue
		}
		if opts.DryRun {
			log.Printf("[CubeEngine] dry-run native sandbox missing cri=%s sandbox=%s", pod.cri, pod.sandbox)
			continue
		}
		due = append(due, pod.cri)
		delete(e.missingSince, pod.cri)
	}
	e.orphanMu.Unlock()

	var errs []error
	for _, id := range toPause {
		if err := e.markNativePaused(id); err != nil {
			errs = append(errs, err)
		}
	}
	for _, id := range due {
		if err := e.markNativeGone(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) markNativePaused(criID string) error {
	pod, err := e.begin(criID)
	if err != nil {
		if status.Code(err) == codes.Aborted {
			log.Printf("[CubeEngine] native-paused confirm skipped cri=%s: %v", criID, err)
			return nil
		}
		return err
	}
	defer e.end(criID)
	if pod == nil || pod.State != podRunning || pod.SandboxID == "" {
		return nil
	}
	log.Printf("[CubeEngine] native sandbox paused, marking paused cri=%s sandbox=%s", criID, pod.SandboxID)
	pod.State = podPaused
	return e.commitSync(*pod)
}

// PruneRouteIfAbsent calls drop only when this CRI id has no local record.
// drop runs before the inflight lock is released, so a concurrent coldCreate
// cannot publish a replacement route that this prune then deletes.
func (e *Engine) PruneRouteIfAbsent(id string, drop func() error) (bool, error) {
	if e == nil || id == "" {
		return false, nil
	}
	pod, err := e.begin(id)
	if err != nil {
		if status.Code(err) == codes.Aborted {
			log.Printf("[CubeEngine] route prune skipped cri=%s: %v", id, err)
			return false, nil
		}
		return false, err
	}
	defer e.end(id)
	if pod != nil || drop == nil {
		return false, nil
	}
	if err := drop(); err != nil {
		return false, err
	}
	return true, nil
}

func (e *Engine) markNativeGone(ctx context.Context, criID string) error {
	pod, err := e.begin(criID)
	if err != nil {
		if status.Code(err) == codes.Aborted {
			log.Printf("[CubeEngine] native-missing confirm skipped cri=%s: %v", criID, err)
			return nil
		}
		return err
	}
	defer e.end(criID)
	if pod == nil || pod.State != podRunning || pod.SandboxID == "" {
		return nil
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	listed, err := e.client.List(listCtx)
	if err != nil {
		log.Printf("[CubeEngine] native-missing confirm skipped cri=%s: %v", criID, err)
		return nil
	}
	for _, item := range listed {
		if item.ID == pod.SandboxID {
			return nil
		}
	}
	log.Printf("[CubeEngine] native sandbox missing, marking NOTREADY cri=%s sandbox=%s", criID, pod.SandboxID)
	pod.State = podStopped
	pod.StoppedAt = time.Now()
	pod.SandboxIP = ""
	if pod.ContainerState == ctrRunning {
		pod.ContainerState = ctrExited
		pod.ContainerFinishedAt = pod.StoppedAt
		pod.ContainerExitCode = 0
	}
	return e.commitSync(*pod)
}
