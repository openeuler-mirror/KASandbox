package telemetry

import (
	"os"

	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// logQueueSize is the queue of the log batch processor. The SDK's 2048 records
// fill in a burst of a few hundred starts or pauses, each of which logs a few
// dozen lines, and records that do not fit are dropped with only a warning of
// the OTEL SDK itself. OTEL_BLRP_MAX_QUEUE_SIZE, when set, still decides.
const logQueueSize = 32768

func logBatchOptions() []sdklog.BatchProcessorOption {
	if os.Getenv("OTEL_BLRP_MAX_QUEUE_SIZE") != "" {
		return nil
	}

	return []sdklog.BatchProcessorOption{sdklog.WithMaxQueueSize(logQueueSize)}
}
