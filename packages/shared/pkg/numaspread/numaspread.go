// Package numaspread gives each sandbox a home NUMA node and runs the bulk copies of its memory there, so the
// copies of many sandboxes do not all go through the memory controller of the node of the thread that woke them.
package numaspread

import "context"

// Home is the home node of a sandbox; the zero value names no node.
type Home struct {
	node int
	set  bool
}

// Node returns the node number and whether h names one.
func (h Home) Node() (int, bool) { return h.node, h.set }

type homeKey struct{}

// With returns ctx carrying h for the workers started under it.
func (h Home) With(ctx context.Context) context.Context {
	if !h.set {
		return ctx
	}

	return context.WithValue(ctx, homeKey{}, h)
}

// From returns the home node carried by ctx.
func From(ctx context.Context) (int, bool) {
	h, ok := ctx.Value(homeKey{}).(Home)
	if !ok {
		return 0, false
	}

	return h.node, h.set
}

type detachedKey struct{}

// Detached marks the copies done under ctx as ones no request waits for, such as a pause's background export:
// Pin counts them but never binds them and Prefer leaves their pages alone, as bound threads delay the rest.
func Detached(ctx context.Context) context.Context {
	return context.WithValue(ctx, detachedKey{}, true)
}

func detached(ctx context.Context) bool {
	v, _ := ctx.Value(detachedKey{}).(bool)

	return v
}

func noop() {}
