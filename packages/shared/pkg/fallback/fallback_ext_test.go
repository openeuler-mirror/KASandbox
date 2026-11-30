package fallback

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/sys/unix"
)

func TestErrno(t *testing.T) {
	t.Parallel()

	require.Equal(t, "EINVAL", Errno(fmt.Errorf("madvise: %w", unix.EINVAL)))
	require.Equal(t, "ENOSPC", Errno(errors.Join(errors.New("x"), unix.ENOSPC)))
	require.Equal(t, "error", Errno(errors.New("plain")))
	require.Equal(t, "error", Errno(nil))
}

// Note reaches the global meter provider set after the counter was made.
//
//nolint:paralleltest // sets the global meter provider
func TestNoteCounts(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	saved := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(saved)
		_ = provider.Shutdown(context.Background())
	})

	Note(t.Context(), "test.path", "EINVAL")
	Note(nil, "test.path", "EINVAL") //nolint:staticcheck // a nil ctx is allowed

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricName {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				path, _ := dp.Attributes.Value("path")
				require.Equal(t, "test.path", path.AsString())
				total += dp.Value
			}
		}
	}
	require.Equal(t, int64(2), total)
}
