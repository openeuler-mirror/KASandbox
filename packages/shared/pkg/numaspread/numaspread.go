// Package numaspread gives each sandbox a home NUMA node and lets the workers
// that move a sandbox's memory in bulk run on that node.
//
// Without it the threads doing the copies run wherever the scheduler puts
// them, and the kernel prefers CPUs near the thread that woke them. When the
// api that sends the requests is bound to one node, the orchestrator threads
// it wakes gather on that node as well, and the copies of many sandboxes at
// once all read through, and allocate their pages on, one memory controller.
// Measured on a Kunpeng 950 host (2 sockets, 4 NUMA nodes) with 100
// concurrent in-place checkpoints: the orchestrator ran 57% of its CPU time on
// the api's node instead of 27%, used 41% more CPU, and the checkpoints took
// 18% longer.
//
// With E2B_NUMA_SPREAD_WORKERS=1 a sandbox gets a home node when it first
// starts, the nodes taken in turn, and keeps it when it is resumed. The
// prefetch at every start and resume takes the pages it copies into guest
// memory from the home node (Prefer) without moving its thread, so the memory
// of sandboxes started one at a time is spread over the nodes as well. While
// copies for sandboxes at home on other nodes are in progress, a bulk copy
// done for it binds its thread to the CPUs of that node for the duration of
// the copy (Pin): the export of its memory at a checkpoint, the upload of the
// snapshot files to local storage, and the prefetch into its memory at resume.
// The export, upload and harvest a pause leaves running after it returns are
// never bound (Detached). A copy with no other node busy is left where the
// scheduler put it: with one sandbox at a time there is nothing to spread, and
// binding such copies anyway made single checkpoints 4.5 ms slower on the same
// host. The page faults of the guest and everything else run as before.
package numaspread

import "context"

// Home is the home node of a sandbox. The zero value is no node: work done
// under it runs wherever the scheduler puts it.
type Home struct {
	node int
	set  bool
}

// Node returns the node number and whether h names one.
func (h Home) Node() (int, bool) { return h.node, h.set }

type homeKey struct{}

// With returns ctx carrying h for the workers started under it, or ctx itself
// when h names no node.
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

// Detached returns ctx marking the copies done under it as ones no request
// waits for, such as the export and upload a pause leaves running after it
// returns. Pin counts them for their home node but never binds them, and
// Prefer leaves their pages to the default policy. Binding a copy only pays
// off for the request that waits for it; while many copies are bound, the
// threads they hold delay the rest of the process. With these copies bound,
// 100 concurrent pauses on a Kunpeng 950 host took 39% longer than with
// spreading off; left unbound, 29% less.
func Detached(ctx context.Context) context.Context {
	return context.WithValue(ctx, detachedKey{}, true)
}

func detached(ctx context.Context) bool {
	v, _ := ctx.Value(detachedKey{}).(bool)

	return v
}

func noop() {}
