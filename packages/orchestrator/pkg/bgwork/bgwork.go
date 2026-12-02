// Package bgwork counts the sandbox work that outlives its caller (NBD teardown, deferred cleanup) as outstanding work:
// it holds NBD devices, network slots and cache files, which a node stopped meanwhile leaves to the next start.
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

// Track counts one piece of background work until the returned function is called (once, however often).
func Track(kind string) func() {
	c := counter(kind)
	c.Add(1)
	total.Add(1)

	return sync.OnceFunc(func() {
		c.Add(-1)
		total.Add(-1)
	})
}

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
