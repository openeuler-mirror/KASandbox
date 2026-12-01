//go:build linux

package server

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"
	"github.com/e2b-dev/infra/packages/shared/pkg/retry"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

// defaultUploadRetryPolicy is the retry policy for pause-snapshot uploads:
// retry with a fresh per-attempt timeout under the total budget, with
// exponential backoff.
func defaultUploadRetryPolicy() retry.Policy {
	return retry.Policy{
		TotalBudget:    uploadTotalBudget,
		AttemptTimeout: uploadTimeout,
		InitialBackoff: uploadRetryInitialBackoff,
		MaxBackoff:     uploadRetryMaxBackoff,
		Multiplier:     uploadRetryBackoffMultiplier,
	}
}

// isRetryableUploadErr classifies an upload failure. The default is RETRYABLE:
// a lost snapshot is unrecoverable and cascades to descendants, so a wasted
// retry is far cheaper than dropping a recoverable build. Only genuinely
// terminal conditions stop the loop.
func isRetryableUploadErr(err error) bool {
	switch {
	case errors.Is(err, build.NoDiffError{}):
		return false // nothing to upload
	case errors.Is(err, storage.ErrObjectNotExist):
		return false // source vanished; retry cannot recover it
	case errors.Is(err, fs.ErrNotExist):
		// The local diff, snapfile or metadata file is gone: the sandbox was
		// resumed and destroyed while this upload waited its turn, and its
		// files were cleaned up. Sealed diffs exist before the upload opens
		// them, so the file never comes back; retrying only holds a graceful
		// shutdown until the total budget runs out.
		return false
	case errors.Is(err, context.Canceled):
		return false // parent cancelled (shutdown)
	case errors.Is(err, build.ErrDeferredSealFailed):
		return false // deferred rootfs seal ran once and failed; it never re-runs
	case errors.Is(err, block.ErrMemoryExportFailed):
		return false // the memory export ran once and failed; its result is latched
	default:
		// Includes per-attempt context.DeadlineExceeded, GCS 401/503, rate
		// limiting, and unknown errors — all worth retrying within the budget.
		return true
	}
}

// lostExportTTL is how long a build whose memory export failed stays refused;
// longer than a paused snapshot stays in the template cache.
const lostExportTTL = 24 * time.Hour

// lostExportsMax bounds the record; a node never has that many failed exports
// unless its cache disk is broken, and then the oldest are dropped first.
const lostExportsMax = 4096

// lostExports holds the builds whose memory export into the local cache failed
// (block.ErrMemoryExportFailed), with the time of the failure. Their snapshot
// never reached storage and the local copy cannot be read, so a resume of them
// on this node can only fail. Upstream left such a build in the template
// cache: the upload retried the latched error for its whole 2 h budget before
// anything was counted, and a resume on this node started from a memfile whose
// every read failed. The template itself is left alone, as a sandbox resumed
// from it by a checkpoint may still use it.
var lostExports = struct {
	sync.Mutex
	at map[string]time.Time
}{at: make(map[string]time.Time)}

// markLostExport records buildID when uploadErr is a failed memory export.
func markLostExport(buildID string, uploadErr error) {
	if buildID == "" || !errors.Is(uploadErr, block.ErrMemoryExportFailed) {
		return
	}
	now := time.Now()

	lostExports.Lock()
	defer lostExports.Unlock()
	if len(lostExports.at) >= lostExportsMax {
		var oldest string
		for id, t := range lostExports.at {
			if now.Sub(t) >= lostExportTTL {
				delete(lostExports.at, id)
			} else if oldest == "" || t.Before(lostExports.at[oldest]) {
				oldest = id
			}
		}
		if len(lostExports.at) >= lostExportsMax {
			delete(lostExports.at, oldest)
		}
	}
	lostExports.at[buildID] = now
}

// lostExportRefusal refuses a resume of a build whose memory export failed on
// this node, before it takes any slot, as a snapshot whose files are missing.
func lostExportRefusal(sandboxID, buildID string) error {
	lostExports.Lock()
	at, ok := lostExports.at[buildID]
	lostExports.Unlock()
	if !ok || time.Since(at) >= lostExportTTL {
		return nil
	}

	return status.Errorf(codes.FailedPrecondition,
		"sandbox files for '%s' were lost on this node: the memory export of build %s failed", sandboxID, buildID)
}
