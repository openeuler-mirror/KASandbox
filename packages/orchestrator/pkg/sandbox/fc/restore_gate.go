package fc

import "context"

// RestoreGate bounds how many sandboxes load their snapshot at once: Process.Resume enters it right before the load
// and leaves it once the VM runs. After a StartExitError it stays entered for the retry of the start, so whoever puts
// a gate into the context leaves it in the end; Enter passes at once while the slot is held, and Leave is idempotent.
type RestoreGate interface {
	Enter(ctx context.Context) error
	Leave()
}

type restoreGateKey struct{}

// WithRestoreGate returns a context whose Process.Resume calls go through gate.
func WithRestoreGate(ctx context.Context, gate RestoreGate) context.Context {
	return context.WithValue(ctx, restoreGateKey{}, gate)
}

func restoreGateFrom(ctx context.Context) RestoreGate {
	gate, _ := ctx.Value(restoreGateKey{}).(RestoreGate)

	return gate
}

// RestoreGateFrom returns the gate WithRestoreGate put into ctx, or nil.
func RestoreGateFrom(ctx context.Context) RestoreGate {
	return restoreGateFrom(ctx)
}
