// Package fallback counts the times an optimization falls back at runtime to the slower or upstream path.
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

const MetricName = "orchestrator.fallback"

var counter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/shared/pkg/fallback").
	Int64Counter(MetricName,
		metric.WithDescription("Times an optimization fell back to the slower or upstream path, by path and reason")))

// Note counts one fallback of path (a fixed name such as "fc.spawner") for reason (a fixed word or Errno);
// both are metric attributes, so never an ID or a file path.
func Note(ctx context.Context, path, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	counter.Add(ctx, 1, metric.WithAttributes(attribute.String("path", path), attribute.String("reason", reason)))
}

// Errno returns the name of the errno err carries, such as "EINVAL", or "error".
func Errno(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if name := unix.ErrnoName(errno); name != "" {
			return name
		}
	}

	return "error"
}
