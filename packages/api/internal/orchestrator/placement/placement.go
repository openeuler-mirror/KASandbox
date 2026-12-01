package placement

import (
	"context"
	"math/rand/v2"
	"time"

	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/api/internal/orchestrator/nodemanager"
	"github.com/e2b-dev/infra/packages/api/internal/utils"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
)

var tracer = otel.Tracer("github.com/e2b-dev/infra/packages/api/internal/orchestrator/placement")

// PlacementResult carries the outcome of a placement attempt alongside the error.
type PlacementResult struct {
	// Node is the node the sandbox was placed on, or nil on failure.
	Node *nodemanager.Node
	// WarmedNode is the first node that attempted the create before a timeout,
	// whose cache is warmest; nil unless TimedOut.
	WarmedNode *nodemanager.Node
	// TimedOut reports whether placement failed due to context cancellation/deadline.
	TimedOut bool
	// Response is the successful create's RPC response; nil on failure.
	Response *orchestrator.SandboxCreateResponse
}

// Algorithm defines the interface for sandbox placement strategies.
// Implementations should choose an optimal node based on available resources
// and current load distribution.
type Algorithm interface {
	chooseNode(ctx context.Context, nodes []*nodemanager.Node, nodesExcluded map[string]struct{}, requested nodemanager.SandboxResources, cpu CPURequirement, features FeatureRequirement, filterByLabels bool, requiredLabels []string) (*nodemanager.Node, error)
}

// PlaceSandbox derives sbxRequest's orchestrator-capability requirement and
// places it. The requirement is read off the request rather than supplied by
// the caller, so it cannot disagree with the bytes the orchestrator receives.
func PlaceSandbox(
	ctx context.Context,
	algorithm Algorithm,
	clusterNodes []*nodemanager.Node,
	preferredNode *nodemanager.Node,
	sbxRequest *orchestrator.SandboxCreateRequest,
	cpu CPURequirement,
	labelFilteringEnabled bool,
	requiredLabels []string,
) (PlacementResult, error) {
	logSandboxCreateRequest(ctx, sbxRequest)

	return placeSandbox(ctx, algorithm, clusterNodes, preferredNode, sbxRequest, cpu, requiredFeatures(sbxRequest), labelFilteringEnabled, requiredLabels)
}

func placeSandbox(
	ctx context.Context,
	algorithm Algorithm,
	clusterNodes []*nodemanager.Node,
	preferredNode *nodemanager.Node,
	sbxRequest *orchestrator.SandboxCreateRequest,
	cpu CPURequirement,
	features FeatureRequirement,
	labelFilteringEnabled bool,
	requiredLabels []string,
) (PlacementResult, error) {
	ctx, span := tracer.Start(ctx, "place-sandbox")
	defer span.End()

	nodesExcluded := make(map[string]struct{})
	var refused refusalRound
	var err error

	var node *nodemanager.Node
	// Vetted here rather than trusted: the preferred node skips chooseNode, so
	// affinity would otherwise outrank the CPU and feature requirements on
	// every resume.
	if preferredNode != nil && NodeSatisfiesCPU(preferredNode, cpu) && NodeSatisfiesFeatures(preferredNode, features) {
		node = preferredNode
	}

	// Reported before the loop so a too-old fleet does not reach the caller as a
	// timeout after burning the deadline on nodes that can never serve it. An
	// empty cluster and an already-cancelled request are left to the loop, which
	// classifies them better.
	if node == nil && len(clusterNodes) > 0 && ctx.Err() == nil && !anyNodeSatisfiesFeatures(clusterNodes, features) {
		return PlacementResult{}, UnsupportedFeatureError{Features: features.FeatureNames(), MinVersion: features.MinVersion()}
	}

	// First node that attempted the create (not a fast ResourceExhausted refusal).
	var firstTriedNode *nodemanager.Node

	var lastCreateErr error

	// failed reports the warming node only when the failure was caused by the
	// request context being cancelled or timing out (ctx.Err() != nil). Hard
	// failures (where the context is still live) carry no node, so callers never
	// pin a retry to a node that genuinely refused the sandbox.
	//
	// TODO [EN-1099]: We key off ctx.Err() rather than the gRPC status code because
	// the orchestrator currently collapses a timed-out resume into codes.Internal
	// (it folds the deadline cause into the message, not the code),
	// so the code alone cannot tell a timeout apart from a hard failure.
	failed := func(err error) (PlacementResult, error) {
		if ctx.Err() == nil {
			return PlacementResult{}, err
		}

		return PlacementResult{WarmedNode: firstTriedNode, TimedOut: true}, err
	}

	attempt := 0
	refusals := 0

	// Nothing but capacity refusals before the deadline is capacity, not a slow placement.
	deadline := func() (PlacementResult, error) {
		if attempt == 0 && refusals > 0 {
			return failed(NoNodesAvailableError{})
		}

		return failed(PlacementTimeoutError{Attempts: attempt})
	}

	for attempt < maxRetries {
		select {
		case <-ctx.Done():
			return deadline()
		default:
			// Continue
		}

		if node != nil {
			telemetry.ReportEvent(ctx, "Placing sandbox on the preferred node", telemetry.WithNodeID(node.ID))
		} else {
			// Every node left refused: wait, then try them again.
			if refused.exhausted(clusterNodes, nodesExcluded) {
				if !refused.backoff(ctx) {
					return deadline()
				}

				continue
			}
			if len(nodesExcluded) >= len(clusterNodes) {
				if lastCreateErr != nil {
					return failed(SandboxCreateError{Attempts: attempt, LastErr: lastCreateErr})
				}

				return failed(NoNodesAvailableError{})
			}

			_, endChooseNode := perftrace.Phase(ctx, "placement.chooseNode")
			node, err = algorithm.chooseNode(ctx, clusterNodes, refused.excluded(nodesExcluded), nodemanager.SandboxResources{CPUs: sbxRequest.GetSandbox().GetVcpu(), MiBMemory: sbxRequest.GetSandbox().GetRamMb()}, cpu, features, labelFilteringEnabled, requiredLabels)
			endChooseNode()
			if err != nil {
				// The nodes left cannot take it, but some that refused might.
				if refused.pending() {
					if !refused.backoff(ctx) {
						return deadline()
					}

					continue
				}
				// A create was already attempted: its error explains the failure
				// better than the empty candidate set it caused.
				if lastCreateErr != nil {
					return failed(SandboxCreateError{Attempts: attempt, LastErr: lastCreateErr})
				}

				return failed(err)
			}

			telemetry.ReportEvent(ctx, "Placing sandbox on the node", telemetry.WithNodeID(node.ID))
		}

		_, endStartPlacing := perftrace.Phase(ctx, "placement.StartPlacing")
		node.PlacementMetrics.StartPlacing(sbxRequest.GetSandbox().GetSandboxId(), nodemanager.SandboxResources{
			CPUs:      sbxRequest.GetSandbox().GetVcpu(),
			MiBMemory: sbxRequest.GetSandbox().GetRamMb(),
		})
		endStartPlacing()

		ctx, span := tracer.Start(ctx, "create-sandbox")
		span.SetAttributes(
			telemetry.WithNodeID(node.ID),
			telemetry.WithClusterID(node.ClusterID),
		)
		// The collector attaches the orchestrator-side breakdown of the same
		// sandbox under this phase. The call uses the phase's ctx so that the
		// client stats handler can record the send and receive times as its
		// child phases.
		createCtx, endNodeCreate := perftrace.Phase(ctx, "node.SandboxCreate (gRPC)")
		resp, err := node.SandboxCreate(createCtx, sbxRequest)
		endNodeCreate()
		span.End()
		if err == nil {
			_, endOptimisticAdd := perftrace.Phase(ctx, "placement.OptimisticAdd")
			node.PlacementMetrics.Success(sbxRequest.GetSandbox().GetSandboxId())

			// Optimistic update: assume resources are occupied after successful creation.
			// Manually update node.metrics with the newly allocated resources.
			// This will be overwritten by the next real Metrics report for auto-correction.
			node.OptimisticAdd(nodemanager.SandboxResources{
				CPUs:      sbxRequest.GetSandbox().GetVcpu(),
				MiBMemory: sbxRequest.GetSandbox().GetRamMb(),
			})
			endOptimisticAdd()

			return PlacementResult{Node: node, Response: resp}, nil
		}

		failedNode := node
		node = nil

		st, ok := status.FromError(err)
		statusCode := codes.Internal
		if ok {
			statusCode = st.Code()
		}

		// Remember the first node that got far enough to actually attempt the
		// sandbox (i.e. did not refuse with ResourceExhausted).
		if statusCode != codes.ResourceExhausted && firstTriedNode == nil {
			firstTriedNode = failedNode
		}

		switch statusCode {
		case codes.ResourceExhausted:
			refusals++
			refused.add(failedNode.ID)
			failedNode.PlacementMetrics.Skip(sbxRequest.GetSandbox().GetSandboxId())
			logger.L().Warn(ctx, "Node exhausted, trying another node", logger.WithSandboxID(sbxRequest.GetSandbox().GetSandboxId()), logger.WithNodeID(failedNode.ID), zap.Error(utils.UnwrapGRPCError(err)))
		default:
			nodesExcluded[failedNode.ID] = struct{}{}
			failedNode.PlacementMetrics.Fail(sbxRequest.GetSandbox().GetSandboxId())
			logger.L().Error(ctx, "Failed to create sandbox", logger.WithSandboxID(sbxRequest.GetSandbox().GetSandboxId()), logger.WithTemplateID(sbxRequest.GetSandbox().GetTemplateId()), logger.WithBuildID(sbxRequest.GetSandbox().GetBuildId()), logger.WithNodeID(failedNode.ID), zap.Int("attempt", attempt+1), zap.Error(utils.UnwrapGRPCError(err)))
			lastCreateErr = err
			attempt++
		}
	}

	// A deadline hitting mid-create is a timeout, not a node failure.
	if ctx.Err() != nil {
		return deadline()
	}

	return failed(SandboxCreateError{Attempts: attempt, LastErr: lastCreateErr})
}

// The wait before a request tries again the nodes that all turned it away with
// ResourceExhausted: refusalBackoffBase doubling up to refusalBackoffMax, each
// wait a random time between half the value and the value.
var (
	refusalBackoffBase = 100 * time.Millisecond
	refusalBackoffMax  = 2 * time.Second
)

// refusalRound keeps the nodes that turned a create away with ResourceExhausted out
// of the next choices of the same request, until every node left has refused;
// the request then waits a backoff and tries them all again. Upstream chose
// again at once among all nodes, so a node that refuses fast (a starting slot
// wait cut short with E2B_START_SLOT_WAIT_MS) could be chosen over and over
// with no pause until the deadline, while other nodes had room.
type refusalRound struct {
	refused map[string]struct{}
	rounds  int
}

func (r *refusalRound) add(nodeID string) {
	if r.refused == nil {
		r.refused = make(map[string]struct{})
	}
	r.refused[nodeID] = struct{}{}
}

// excluded returns the nodes the next choice must skip: those excluded for
// good, and those that refused in this round.
func (r *refusalRound) excluded(hard map[string]struct{}) map[string]struct{} {
	if len(r.refused) == 0 {
		return hard
	}
	all := make(map[string]struct{}, len(hard)+len(r.refused))
	for id := range hard {
		all[id] = struct{}{}
	}
	for id := range r.refused {
		all[id] = struct{}{}
	}

	return all
}

// exhausted reports whether some node refused in this round and every node not
// excluded for good has.
func (r *refusalRound) exhausted(nodes []*nodemanager.Node, hard map[string]struct{}) bool {
	if len(r.refused) == 0 {
		return false
	}
	for _, n := range nodes {
		_, isHard := hard[n.ID]
		_, isRefused := r.refused[n.ID]
		if !isHard && !isRefused {
			return false
		}
	}

	return true
}

// pending reports whether some node refused in this round.
func (r *refusalRound) pending() bool { return len(r.refused) > 0 }

// backoff ends the round: it waits, then lets every refused node be chosen
// again. It returns false when ctx ends first.
func (r *refusalRound) backoff(ctx context.Context) bool {
	d := refusalBackoffMax
	if r.rounds < 16 {
		d = min(refusalBackoffBase<<r.rounds, refusalBackoffMax)
	}
	r.rounds++
	r.refused = nil
	d = d/2 + rand.N(d/2+1)

	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// logSandboxCreateRequest 分层打印 SandboxCreateRequest 的所有字段
func logSandboxCreateRequest(ctx context.Context, req *orchestrator.SandboxCreateRequest) {
	if req == nil {
		logger.L().Debug(ctx, "Sandbox create request is nil")
		return
	}

	sbx := req.GetSandbox()
	if sbx == nil {
		logger.L().Debug(ctx, "Sandbox create request has nil sandbox")
		return
	}

	fields := []zap.Field{
		logger.WithSandboxID(sbx.GetSandboxId()),
		zap.String("base_template_id", sbx.GetBaseTemplateId()),
		zap.String("template_id", sbx.GetTemplateId()),
		zap.String("team_id", sbx.GetTeamId()),
		zap.String("build_id", sbx.GetBuildId()),
		zap.String("execution_id", sbx.GetExecutionId()),
		zap.String("kernel_version", sbx.GetKernelVersion()),
		zap.String("firecracker_version", sbx.GetFirecrackerVersion()),
		zap.String("envd_version", sbx.GetEnvdVersion()),
		zap.String("envd_access_token", sbx.GetEnvdAccessToken()),
		zap.Int64("vcpu", sbx.GetVcpu()),
		zap.Int64("ram_mb", sbx.GetRamMb()),
		zap.Int64("max_sandbox_length_hours", sbx.GetMaxSandboxLength()),
		zap.Int64("total_disk_size_mb", sbx.GetTotalDiskSizeMb()),
		zap.Bool("huge_pages", sbx.GetHugePages()),
		zap.Bool("snapshot", sbx.GetSnapshot()),
		zap.Bool("auto_pause", sbx.GetAutoPause()),
		zap.Bool("allow_internet_access", sbx.GetAllowInternetAccess()),
		zap.Any("metadata", sbx.GetMetadata()),
		zap.Any("env_vars", sbx.GetEnvVars()),
	}

	if req.StartTime != nil {
		fields = append(fields, zap.Time("start_time", req.StartTime.AsTime()))
	}
	if req.EndTime != nil {
		fields = append(fields, zap.Time("end_time", req.EndTime.AsTime()))
	}

	// Alias
	if sbx.Alias != nil {
		fields = append(fields, zap.Stringp("alias", sbx.Alias))
	} else {
		fields = append(fields, zap.String("alias", "<nil>"))
	}

	// Network
	net := sbx.GetNetwork()
	if net != nil {
		netMap := map[string]interface{}{}
		if egress := net.GetEgress(); egress != nil {
			netMap["egress"] = map[string]interface{}{
				"allowed_cidrs":   egress.GetAllowedCidrs(),
				"denied_cidrs":    egress.GetDeniedCidrs(),
				"allowed_domains": egress.GetAllowedDomains(),
			}
		} else {
			netMap["egress"] = nil
		}
		if ingress := net.GetIngress(); ingress != nil {
			ingressMap := map[string]interface{}{}
			if ingress.TrafficAccessToken != nil {
				ingressMap["traffic_access_token"] = *ingress.TrafficAccessToken
			} else {
				ingressMap["traffic_access_token"] = nil
			}
			if ingress.MaskRequestHost != nil {
				ingressMap["mask_request_host"] = *ingress.MaskRequestHost
			} else {
				ingressMap["mask_request_host"] = nil
			}
			netMap["ingress"] = ingressMap
		} else {
			netMap["ingress"] = nil
		}
		fields = append(fields, zap.Any("network", netMap))
	} else {
		fields = append(fields, zap.String("network", "<nil>"))
	}

	// VolumeMounts
	vms := sbx.GetVolumeMounts()
	if len(vms) > 0 {
		vmList := make([]map[string]string, 0, len(vms))
		for _, vm := range vms {
			vmList = append(vmList, map[string]string{
				"id":   vm.GetId(),
				"path": vm.GetPath(),
				"type": vm.GetType(),
				"name": vm.GetName(),
			})
		}
		fields = append(fields, zap.Any("volume_mounts", vmList))
	} else {
		fields = append(fields, zap.String("volume_mounts", "[]"))
	}

	// AutoResume
	ar := sbx.GetAutoResume()
	if ar != nil {
		fields = append(fields, zap.String("auto_resume_policy", ar.GetPolicy()))
	} else {
		fields = append(fields, zap.String("auto_resume", "<nil>"))
	}

	logger.L().Debug(ctx, "Sandbox create request details", fields...)
}
