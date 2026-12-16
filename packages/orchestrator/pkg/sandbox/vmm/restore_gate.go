package vmm

import "context"

// RestoreGate is a starting slot held across Process.Resume, which leaves it
// once the VM is running (or when a non-retriable error ends the start);
// whoever puts a gate into the context leaves it in the end too, so Leave is
// idempotent.
type RestoreGate interface {
	Leave()
}

type restoreGateKey struct{}

// WithRestoreGate returns a context whose Process.Resume calls go through gate.
func WithRestoreGate(ctx context.Context, gate RestoreGate) context.Context {
	return context.WithValue(ctx, restoreGateKey{}, gate)
}

// RestoreGateFrom returns the gate WithRestoreGate put into ctx, or nil.
func RestoreGateFrom(ctx context.Context) RestoreGate {
	gate, _ := ctx.Value(restoreGateKey{}).(RestoreGate)

	return gate
}
