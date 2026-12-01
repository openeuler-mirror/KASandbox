// Package bgwork counts the work the sandbox packages hand to the background
// after their caller has returned: a rootfs device torn down once Firecracker
// has exited (E2B_NBD_ASYNC_TEARDOWN), a sandbox cleanup deferred until
// Firecracker exits (E2B_PAUSE_DEFER_FC_EXIT). That work holds NBD devices,
// network slots and cache files; a node stopped while it runs leaves them to
// the cleanup of its next start. It counts in the outstanding work the node
// reports, and in orchestrator.background.inflight{kind}.
package bgwork

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// Kinds of background work.
const (
	NBDTeardown     = "nbd_teardown"
	DeferredCleanup = "deferred_cleanup"
)

var (
	total  atomic.Int64
	byKind sync.Map // kind -> *atomic.Int64
)

func counter(kind string) *atomic.Int64 {
	c, _ := byKind.LoadOrStore(kind, new(atomic.Int64))

	return c.(*atomic.Int64)
}

// Track counts one piece of background work of kind until the returned
// function is called; calling it more than once counts once.
func Track(kind string) func() {
	c := counter(kind)
	c.Add(1)
	total.Add(1)
	var once sync.Once

	return func() {
		once.Do(func() {
			c.Add(-1)
			total.Add(-1)
		})
	}
}

// Inflight is the background work that has not ended.
func Inflight() int64 { return total.Load() }

var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/bgwork").
	Int64ObservableGauge("orchestrator.background.inflight",
		metric.WithDescription("Background work of the sandboxes that has not ended, by kind"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			byKind.Range(func(k, v any) bool {
				o.Observe(v.(*atomic.Int64).Load(), metric.WithAttributes(attribute.String("kind", k.(string))))

				return true
			})

			return nil
		})))
