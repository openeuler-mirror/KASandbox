package network

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// FlushNamespaceConntrack empties the conntrack table of the slot's namespace
// for a throwaway resumed with egress denied. The throwaway holds the guest
// sockets of the sandbox it was copied from, and its slot may be the one that
// sandbox used, whose connections the table still tracks; the deny-egress chain
// accepts the reply direction of tracked connections, such as those the host
// opened into the original. Call it before the VM runs.
func (s *Slot) FlushNamespaceConntrack(ctx context.Context) error {
	_, span := tracer.Start(ctx, "slot-namespace-conntrack-flush", trace.WithAttributes(
		attribute.String("namespace_id", s.NamespaceID()),
	))
	defer span.End()

	return s.flushNamespaceConntrack(ctx, true)
}
