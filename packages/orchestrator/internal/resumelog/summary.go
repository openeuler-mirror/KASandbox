package resumelog

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
)

type key struct{}

type summary struct {
	mu     sync.Mutex
	fields []zap.Field
}

// Begin shares the outer request's summary with nested resume calls.
// The owner detaches the fields on return so long-lived VM contexts retain no log data.
func Begin(ctx context.Context, traceID, sandboxID string) (context.Context, func()) {
	if ctx.Value(key{}) != nil {
		return ctx, func() {}
	}
	start := time.Now()
	s := &summary{fields: make([]zap.Field, 0, 56)}
	s.fields = append(s.fields, zap.String("traceID", traceID), zap.String("sandbox_id", sandboxID))
	return context.WithValue(ctx, key{}, s), func() {
		s.mu.Lock()
		fields := s.fields
		s.fields = nil
		s.mu.Unlock()
		if fields != nil {
			fields = append(fields, zap.Float64("window_ms", float64(time.Since(start).Microseconds())/1000))
			zap.L().Info("[ResumeSandbox] summary", fields...)
		}
	}
}

// Record is safe for parallel initialization tasks. Ignore work outside the request window.
func Record(ctx context.Context, name string, start time.Time) {
	elapsed := time.Since(start)
	s, _ := ctx.Value(key{}).(*summary)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fields != nil {
		s.fields = append(s.fields, zap.Float64(name, float64(elapsed.Microseconds())/1000))
	}
}
