package fc

import "context"

// RestoreGate bounds how many sandboxes restore their snapshot at the same
// time. When the server limits only the restore stage, it puts a gate into the
// create context; Process.Resume enters it right before loading the snapshot
// and leaves it once the VM runs, so starting the Firecracker processes of the
// next sandboxes overlaps with the restores in flight. A Resume that fails
// with a StartExitError does not leave it, so that the retry of the start
// keeps the slot. Whoever puts a gate into the context must therefore leave
// it once the start is over; Enter must pass at once while the slot is held,
// and Leave must be a no-op once the slot is given back.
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
