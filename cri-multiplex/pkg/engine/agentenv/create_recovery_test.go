package agentenv

import (
	"context"
	"testing"
	"time"

	runtimeapi "github.com/cri-multiplex/pkg/agentenv/runtime/v1"
	"github.com/cri-multiplex/pkg/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestCreateFingerprintSurvivesRestart(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "hex"
		if legacy {
			name = "legacy JSON"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e, lifecycle, admin, _ := newRuntimeNetworkTestEngine(t)
			req := criRunRequest(map[string]string{annTemplate: "template"})
			var rawFingerprint string
			create := lifecycle.create
			lifecycle.create = func(ctx context.Context, req *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
				rawFingerprint = string(req.GetRequestFingerprint())
				return create(ctx, req)
			}
			if _, err := e.RunPodSandbox(ctx, req); err != nil {
				t.Fatal(err)
			}
			if legacy {
				record, _ := e.getPod("cri-1")
				record.RequestFingerprintHex = ""
				record.LegacyFingerprint = rawFingerprint
				if err := e.putPod(record); err != nil {
					t.Fatal(err)
				}
			}
			restored := newWithClients(Config{}, e.store, lifecycle, admin)
			if err := restored.restorePods(); err != nil {
				t.Fatal(err)
			}
			lifecycle.create = func(context.Context, *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
				t.Fatal("restart retried an already running sandbox")
				return nil, nil
			}
			conflict := criRunRequest(map[string]string{annTemplate: "another-template"})
			if _, err := restored.RunPodSandbox(ctx, conflict); status.Code(err) != codes.AlreadyExists {
				t.Fatalf("conflicting create: %v", err)
			}
			if _, err := restored.RunPodSandbox(ctx, req); err != nil {
				t.Fatal(err)
			}
			record, _ := restored.getPod("cri-1")
			if len(record.RequestFingerprintHex) != 64 || record.LegacyFingerprint != "" {
				t.Fatalf("fingerprint was not migrated: %+v", record)
			}
		})
	}
}

func TestRecreateMissingNativeSandboxUsesNewOperation(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "direct"
		if managed {
			name = "kubelet"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e, lifecycle, _, _ := newRuntimeNetworkTestEngine(t)
			req := criRunRequest(map[string]string{annTemplate: "template"})
			if managed {
				req.Config.LogDirectory = "/var/log/pods/" + req.Config.Metadata.Namespace + "_" +
					req.Config.Metadata.Name + "_" + req.Config.Metadata.Uid
			}
			var operations []string
			create := lifecycle.create
			lifecycle.create = func(ctx context.Context, r *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
				operations = append(operations, r.GetOperationId())
				response, err := create(ctx, r)
				if len(operations) == 2 && err == nil {
					response.Sandbox.NativeSandboxId = "019a0000-0000-7000-8000-000000000302"
				}
				return response, err
			}
			first, err := e.RunPodSandbox(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			lifecycle.get = nil
			if _, err := e.StopPodSandbox(ctx, &runtime.StopPodSandboxRequest{PodSandboxId: first.GetPodSandboxId()}); err != nil {
				t.Fatal(err)
			}
			second, err := e.RunPodSandbox(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if second.GetPodSandboxId() != first.GetPodSandboxId() || len(operations) != 2 || operations[0] == operations[1] {
				t.Fatalf("same UID was not recovered with a new operation: %v", operations)
			}
		})
	}
}

func TestReconcileAbandonedCreateChecksOwnership(t *testing.T) {
	ctx := context.Background()
	e, lifecycle, admin, _ := newRuntimeNetworkTestEngine(t)
	req := criRunRequest(map[string]string{annTemplate: "template"})
	const nativeID = "019a0000-0000-7000-8000-000000000301"
	var operationID string
	lifecycle.create = func(_ context.Context, r *runtimeapi.SandboxCreateRequest) (*runtimeapi.SandboxCreateResponse, error) {
		operationID = r.GetOperationId()
		if r.GetTimeoutSeconds() != 10 {
			t.Fatalf("Runtime timeout = %d, want 10 seconds", r.GetTimeoutSeconds())
		}
		return nil, status.Error(codes.DeadlineExceeded, "create did not finish before the deadline")
	}
	createCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := e.RunPodSandbox(createCtx, req); status.Code(err) != codes.DeadlineExceeded {
		t.Fatal(err)
	}
	if _, err := e.RemovePodSandbox(ctx, &runtime.RemovePodSandboxRequest{PodSandboxId: "cri-1"}); err != nil {
		t.Fatal(err)
	}
	record, found := e.getPod("cri-1")
	if !found || record.State != criStateCleanupPending {
		t.Fatal("remove discarded the pending operation")
	}
	admin.getOperation = func(_ context.Context, r *runtimeapi.SandboxOperationGetRequest) (*runtimeapi.OperationStatus, error) {
		if r.GetOperationId() != operationID {
			t.Fatalf("query used another operation ID: %s", r.GetOperationId())
		}
		return &runtimeapi.OperationStatus{
			OperationId: operationID, Action: "create", State: "UNKNOWN",
			Result: map[string]string{"native_sandbox_id": nativeID},
		}, nil
	}
	deletions := 0
	lifecycle.delete = func(_ context.Context, r *runtimeapi.SandboxDeleteRequest) (*runtimeapi.OperationStatus, error) {
		if r.GetNativeSandboxId() != nativeID {
			t.Fatalf("delete used another native ID: %s", r.GetNativeSandboxId())
		}
		deletions++
		return successfulDeleteOperation(r), nil
	}
	if err := e.Reconcile(ctx, engine.ReconcileOptions{}); err != nil || deletions != 0 {
		t.Fatalf("fresh operation was touched: err=%v deletions=%d", err, deletions)
	}
	record.CreateStartedAt = time.Now().Add(-10 * time.Minute)
	if err := e.putPod(record); err != nil {
		t.Fatal(err)
	}
	lifecycle.get = nil
	if err := e.Reconcile(ctx, engine.ReconcileOptions{}); err != nil || deletions != 0 {
		t.Fatalf("unfinished create without a visible VM: err=%v deletions=%d", err, deletions)
	}
	if _, ok := e.getPod("cri-1"); !ok {
		t.Fatal("pending create was dropped before its VM was visible")
	}
	lifecycle.get = func(context.Context, *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
		return &runtimeapi.SandboxInfo{NativeSandboxId: nativeID, ProductSandboxId: "other-pod"}, nil
	}
	if err := e.Reconcile(ctx, engine.ReconcileOptions{}); err == nil || deletions != 0 {
		t.Fatalf("mismatched ownership: err=%v deletions=%d", err, deletions)
	}
	lifecycle.get = func(context.Context, *runtimeapi.SandboxGetRequest) (*runtimeapi.SandboxInfo, error) {
		return &runtimeapi.SandboxInfo{NativeSandboxId: nativeID, ProductSandboxId: "cri-1"}, nil
	}
	if err := e.Reconcile(ctx, engine.ReconcileOptions{DryRun: true}); err != nil || deletions != 0 {
		t.Fatalf("dry-run: err=%v deletions=%d", err, deletions)
	}
	if err := e.Reconcile(ctx, engine.ReconcileOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.getPod("cri-1"); ok || deletions != 1 {
		t.Fatalf("abandoned operation not reclaimed: present=%t deletions=%d", ok, deletions)
	}
}
