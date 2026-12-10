package agentenv

import (
	"context"
	"errors"
	"fmt"
	"time"

	runtimeapi "github.com/cri-multiplex/pkg/agentenv/runtime/v1"
	"github.com/cri-multiplex/pkg/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CleanupSandbox 只清理本后端已记录的 Pod，不接管其他 Sandbox。
func (e *Engine) CleanupSandbox(ctx context.Context, sandboxID, _ string) error {
	if sandboxID == "" {
		return nil
	}
	unlock, err := e.lockSandbox(ctx, sandboxID)
	if err != nil {
		return status.FromContextError(err).Err()
	}
	defer unlock()
	record, found := e.getPod(sandboxID)
	if !found {
		return nil
	}
	if err := e.ensureClients(); err != nil {
		return e.mapRuntimeError(err)
	}
	return e.rollbackPodCreate(ctx, record)
}

// Reconcile 只处理未向调用方确认成功的创建。已 Ready 的投影仍由调用方管理。
func (e *Engine) Reconcile(ctx context.Context, opts engine.ReconcileOptions) error {
	if opts.DryRun {
		return nil
	}
	cutoff := time.Now().Add(-defaultCRIOperationTimeoutSeconds*time.Second - max(0, opts.GracePeriod))
	var errs []error
	for _, record := range e.listPods() {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if !pendingCreateExpired(record, cutoff) {
			continue
		}
		if err := e.reconcilePendingCreate(ctx, record.CRISandboxID, cutoff); err != nil {
			errs = append(errs, fmt.Errorf("reconcile AgentENV sandbox %s: %w", record.CRISandboxID, err))
		}
	}
	return errors.Join(errs...)
}

func pendingCreateExpired(record podRecord, cutoff time.Time) bool {
	if record.State != criStateCreating && record.State != criStateCleanupPending {
		return false
	}
	started := record.CreateStartedAt
	if started.IsZero() {
		started = record.CreatedAt
	}
	return !started.IsZero() && !started.After(cutoff)
}

func (e *Engine) reconcilePendingCreate(ctx context.Context, criID string, cutoff time.Time) error {
	unlock, err := e.lockSandbox(ctx, criID)
	if err != nil {
		return err
	}
	defer unlock()
	record, found := e.getPod(criID)
	if !found || !pendingCreateExpired(record, cutoff) {
		return nil
	}
	if err := e.ensureClients(); err != nil {
		return e.mapRuntimeError(err)
	}
	if record.NativeSandboxID != "" {
		return e.rollbackPodCreate(ctx, record)
	}
	if record.CreateOperationID == "" {
		return fmt.Errorf("pending create has no operation ID")
	}
	operation, err := e.admin.GetOperation(ctx, &runtimeapi.SandboxOperationGetRequest{
		OperationId: record.CreateOperationID,
	})
	if status.Code(err) == codes.NotFound {
		// Runtime 从未接收请求，或操作记录已过期。仍有同业务 ID 的实例时保留记录。
		sandbox, err := e.findRuntimeSandboxByProduct(ctx, criID)
		if err != nil {
			return err
		}
		if sandbox != nil {
			return fmt.Errorf("create operation missing while a matching product sandbox exists")
		}
		return e.deletePod(criID)
	}
	if err != nil {
		return e.mapRuntimeError(err)
	}
	if operation.GetOperationId() != record.CreateOperationID || operation.GetAction() != "create" {
		return fmt.Errorf("Runtime returned a different create operation")
	}
	nativeID := operation.GetResult()["native_sandbox_id"]
	if nativeID == "" {
		// 旧 Runtime 未给未完成的操作返回 native ID。不能按业务 ID 猜测归属。
		if operation.GetState() == "FAILED" {
			sandbox, err := e.findRuntimeSandboxByProduct(ctx, criID)
			if err != nil {
				return err
			}
			if sandbox == nil {
				return e.deletePod(criID)
			}
		}
		return fmt.Errorf("create operation has no native sandbox ID")
	}
	sandbox, err := e.lifecycle.Get(ctx, &runtimeapi.SandboxGetRequest{NativeSandboxId: nativeID})
	if status.Code(err) == codes.NotFound {
		// 创建可能仍在准备 VM，此时 Runtime 尚未发布实例记录。
		if operation.GetState() == "FAILED" || operation.GetState() == "SUCCEEDED" {
			return e.deletePod(criID)
		}
		return nil
	}
	if err != nil {
		return e.mapRuntimeError(err)
	}
	if sandbox.GetNativeSandboxId() != nativeID || sandbox.GetProductSandboxId() != criID {
		return fmt.Errorf("Runtime sandbox does not belong to this CRI create operation")
	}
	record.NativeSandboxID = nativeID
	return e.rollbackPodCreate(ctx, record)
}
