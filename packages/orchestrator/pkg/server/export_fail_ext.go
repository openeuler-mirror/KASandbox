package server

import (
	"errors"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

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
