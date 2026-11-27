//go:build linux

package nbd

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// closeQuiesceKey marks the context Close passes to Quiesce.
type closeQuiesceKey struct{}

// withinClose marks ctx, which carries the close span, as Close's: the Quiesce
// run under it records on that span instead of starting its own.
func withinClose(ctx context.Context) context.Context {
	return context.WithValue(ctx, closeQuiesceKey{}, true)
}

// startQuiesceSpan returns the span Quiesce records its step events and a
// writeback failure on, and the function that ends it. Under Close that is the
// close span, which Close ends after Teardown, so a full close still leaves one
// "direct-path-mount-close" span with every step and the failure mark. A
// Quiesce on its own, as the rootfs close with the background teardown runs it,
// gets a "direct-path-mount-quiesce" span.
func startQuiesceSpan(ctx context.Context) (context.Context, trace.Span, func()) {
	if ctx.Value(closeQuiesceKey{}) != nil {
		return ctx, trace.SpanFromContext(ctx), func() {}
	}

	ctx, span := tracer.Start(ctx, "direct-path-mount-quiesce") //nolint:spancheck // ended by the returned function

	return ctx, span, func() { span.End() } //nolint:spancheck // the caller ends it
}
