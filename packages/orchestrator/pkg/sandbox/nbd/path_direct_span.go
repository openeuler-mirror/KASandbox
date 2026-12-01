//go:build linux

package nbd

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

type closeQuiesceKey struct{}

// withinClose marks ctx as Close's, so the Quiesce run under it records on the close span.
func withinClose(ctx context.Context) context.Context {
	return context.WithValue(ctx, closeQuiesceKey{}, true)
}

// startQuiesceSpan returns the span Quiesce records on and its end function: under Close the close span, which Close
// ends, so a full close still leaves one span with every step; otherwise a "direct-path-mount-quiesce" span.
func startQuiesceSpan(ctx context.Context) (context.Context, trace.Span, func()) {
	if ctx.Value(closeQuiesceKey{}) != nil {
		return ctx, trace.SpanFromContext(ctx), func() {}
	}
	ctx, span := tracer.Start(ctx, "direct-path-mount-quiesce") //nolint:spancheck // ended by the returned function

	return ctx, span, func() { span.End() } //nolint:spancheck // the caller ends it
}
