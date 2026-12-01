package telemetry

import (
	"context"
	"fmt"
	"os"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/log"
	nooplog "go.opentelemetry.io/otel/log/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/grpc/encoding/gzip"
)

// logQueueSize is the queue of the log batch processor. The SDK's 2048 records
// fill in a burst of a few hundred starts or pauses, each of which logs a few
// dozen lines, and records that do not fit are dropped with only a warning of
// the OTEL SDK itself. OTEL_BLRP_MAX_QUEUE_SIZE, when set, still decides.
const logQueueSize = 32768

// LogProvider extends log.LoggerProvider with a Shutdown method
// so the batch processor and exporter are properly flushed on exit.
type LogProvider interface {
	log.LoggerProvider
	Shutdown(ctx context.Context) error
}

type noopLogProvider struct{ nooplog.LoggerProvider }

func (noopLogProvider) Shutdown(context.Context) error { return nil }

func NewNoopLogProvider() LogProvider { return noopLogProvider{} }

func NewLogProvider(ctx context.Context, res *resource.Resource, extraOpts ...otlploggrpc.Option) (LogProvider, error) {
	opts := []otlploggrpc.Option{
		otlploggrpc.WithInsecure(),
		otlploggrpc.WithEndpoint(otelCollectorGRPCEndpoint),
		otlploggrpc.WithCompressor(gzip.Name),
		otlploggrpc.WithMaxRequestSize(otelCollectorMaxRequestSize),
	}
	opts = append(opts, extraOpts...)

	exporter, err := otlploggrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create logs exporter: %w", err)
	}

	var batchOpts []sdklog.BatchProcessorOption
	if os.Getenv("OTEL_BLRP_MAX_QUEUE_SIZE") == "" {
		batchOpts = append(batchOpts, sdklog.WithMaxQueueSize(logQueueSize))
	}

	p := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter, batchOpts...)),
	)

	return p, nil
}
