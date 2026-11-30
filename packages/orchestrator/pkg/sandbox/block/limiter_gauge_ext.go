package block

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// orchestrator.block.limiter{name,state} reports the bounds of the memory
// export that are on, as used and limit: the comparison slots of
// E2B_SKIP_UNCHANGED_MAX_BLOCKS (compare) and those of the expedited
// comparisons (compare_expedited), and the exports in flight against
// E2B_MEMFD_COPY_SPLICE_MAX (splice_exports). A bound that stays at its limit
// is what makes exports, and the huge pages they hold, wait.
var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
	Int64ObservableGauge("orchestrator.block.limiter",
		metric.WithDescription("Bounds of the memory export: used and limit, by name"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			observe := func(name string, used, limit int64) {
				o.Observe(used, metric.WithAttributes(attribute.String("name", name), attribute.String("state", "used")))
				o.Observe(limit, metric.WithAttributes(attribute.String("name", name), attribute.String("state", "limit")))
			}
			if skipBlockSlots != nil {
				observe("compare", int64(len(skipBlockSlots)), int64(cap(skipBlockSlots)))
			}
			if skipUrgentSlots != nil {
				observe("compare_expedited", int64(len(skipUrgentSlots)), int64(cap(skipUrgentSlots)))
			}
			if memfdCopySplice && memfdCopySpliceMax > 0 {
				observe("splice_exports", memfdExportsInFlight.Load(), memfdCopySpliceMax)
			}

			return nil
		})))
