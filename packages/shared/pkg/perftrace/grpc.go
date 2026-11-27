package perftrace

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/stats"
)

// NewGRPCClientHandler returns a timing-only gRPC client stats.Handler. For a
// call to any of fullMethods it records two child phases under the phase the
// calling ctx is in:
//   - "grpc.client send": from the start of the call until the request message
//     is handed to the transport (OutPayload.SentTime);
//   - "grpc.client recv": from the response header (InHeader) until the end of
//     the call (End.EndTime).
//
// It does nothing when ctx carries no Recorder.
func NewGRPCClientHandler(fullMethods ...string) stats.Handler {
	return &clientHandler{methods: methodSet(fullMethods)}
}

// NewGRPCServerHandler returns a timing-only gRPC server stats.Handler: for a
// request to any of fullMethods it puts the time gRPC starts processing it
// (after the request header is received and handed to the handling goroutine)
// into ctx, where ArrivalTime reads it.
func NewGRPCServerHandler(fullMethods ...string) stats.Handler {
	return &serverHandler{methods: methodSet(fullMethods)}
}

func methodSet(fullMethods []string) map[string]struct{} {
	set := make(map[string]struct{}, len(fullMethods))
	for _, m := range fullMethods {
		set[m] = struct{}{}
	}

	return set
}

// ArrivalTime returns the request arrival time NewGRPCServerHandler recorded.
func ArrivalTime(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(arrivalKey{}).(time.Time)

	return t, ok
}

type clientHandler struct {
	connNoop

	methods map[string]struct{}
}

// clientCall holds the timing of one call attempt. InHeader is delivered from
// the transport's reader goroutine, the other events on the caller's goroutine.
type clientCall struct {
	mu     sync.Mutex
	begin  time.Time
	header time.Time
}

type clientCallKey struct{}

func (h *clientHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	if sc, _ := ctx.Value(scopeKey{}).(scope); sc.rec == nil {
		return ctx
	}
	if _, ok := h.methods[info.FullMethodName]; !ok {
		return ctx
	}

	return context.WithValue(ctx, clientCallKey{}, &clientCall{})
}

func (h *clientHandler) HandleRPC(ctx context.Context, rs stats.RPCStats) {
	call, ok := ctx.Value(clientCallKey{}).(*clientCall)
	if !ok {
		return
	}

	call.mu.Lock()
	defer call.mu.Unlock()

	switch s := rs.(type) {
	case *stats.Begin:
		call.begin = s.BeginTime
	case *stats.OutPayload:
		AddChildPhase(ctx, "grpc.client send", call.begin, s.SentTime)
	case *stats.InHeader:
		call.header = time.Now()
	case *stats.End:
		if !call.header.IsZero() {
			AddChildPhase(ctx, "grpc.client recv", call.header, s.EndTime)
		}
	}
}

type serverHandler struct {
	connNoop

	methods map[string]struct{}
}

type arrivalKey struct{}

func (h *serverHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	if !enabled {
		return ctx
	}
	if _, ok := h.methods[info.FullMethodName]; !ok {
		return ctx
	}

	return context.WithValue(ctx, arrivalKey{}, time.Now())
}

func (h *serverHandler) HandleRPC(context.Context, stats.RPCStats) {}

// connNoop implements the connection methods of stats.Handler as no-ops.
type connNoop struct{}

func (connNoop) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

func (connNoop) HandleConn(context.Context, stats.ConnStats) {}
