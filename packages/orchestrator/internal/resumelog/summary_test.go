package resumelog

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestConcurrentSummary(t *testing.T) {
	var buf bytes.Buffer
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.Lock(zapcore.AddSync(&buf)), zap.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	ctx, end := Begin(t.Context(), "trace", "sandbox")
	child, nestedEnd := Begin(ctx, "trace", "sandbox")
	var wg sync.WaitGroup
	for _, name := range []string{"network_ms", "snapshot_ms", "total_ms"} {
		wg.Go(func() { Record(child, name, time.Now()) })
	}
	wg.Wait()
	nestedEnd()
	if buf.Len() != 0 {
		t.Fatal("nested scope flushed early")
	}
	end()
	Record(child, "late_ms", time.Now())
	end()
	var fields map[string]any
	if err := json.Unmarshal(buf.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"network_ms", "snapshot_ms", "total_ms", "window_ms"} {
		if _, ok := fields[k].(float64); !ok {
			t.Errorf("missing %s", k)
		}
	}
	if fields["sandbox_id"] != "sandbox" || fields["traceID"] != "trace" || fields["late_ms"] != nil {
		t.Fatal(fields)
	}
}
