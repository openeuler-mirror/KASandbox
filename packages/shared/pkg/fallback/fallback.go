// Package fallback counts the times an optimization of this tree falls back
// at runtime to the slower path, or to the path of upstream: a probe that
// fails, a helper process that is gone, a syscall the kernel refuses, a bound
// that is reached. Most such paths used to log once per process or nothing,
// so a node could run degraded for good without anyone seeing it.
package fallback

import (
	"context"
	"errors"
	"syscall"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// MetricName is the name of the counter.
const MetricName = "orchestrator.fallback"

var counter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/shared/pkg/fallback").
	Int64Counter(MetricName,
		metric.WithDescription("Times an optimization fell back to the slower or upstream path, by path and reason")))

// Note counts one fallback of path, a fixed name such as "fc.spawner" or
// "nbd.fail_fast", for reason, a short fixed word or an errno name (Errno);
// never put an ID or a path in either, they are metric attributes.
func Note(ctx context.Context, path, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	counter.Add(ctx, 1, metric.WithAttributes(attribute.String("path", path), attribute.String("reason", reason)))
}

// Errno returns the name of the errno that err carries, such as "EINVAL", or
// "error" when it carries none.
func Errno(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if name := unix.ErrnoName(errno); name != "" {
			return name
		}
	}

	return "error"
}
