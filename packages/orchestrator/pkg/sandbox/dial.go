package sandbox

import (
	"context"
	"net"
	"net/http"
	"time"
)

// envdDialCap bounds the total dialing time as a backstop. Dials normally
// end together with the request they were made for (see
// requestScopedDialTransport).
const envdDialCap = 2 * time.Minute

// dialRequestCtxKey is the context key of the context of the request a dial
// is made for.
type dialRequestCtxKey struct{}

// requestScopedDialTransport hands the request's own context to
// sandboxDialContext. http.Transport dials with a context detached from the
// request's cancellation and deadline, keeping only its values, so without
// this a dial for a request that already gave up (e.g. a health check of a
// sandbox being killed) keeps dialing until envdDialCap. On a recycled
// network slot such a stale dial also triggers ARP for the guest before the
// next sandbox has resumed, which then delays that sandbox's first envd
// connection.
type requestScopedDialTransport struct {
	base http.RoundTripper
}

func (t requestScopedDialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()

	return t.base.RoundTrip(req.WithContext(context.WithValue(ctx, dialRequestCtxKey{}, ctx)))
}

// sandboxDialContext is the DialContext of SandboxHttpTransport. It ends the
// dial together with the request it was made for (see
// requestScopedDialTransport).
func sandboxDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, envdDialCap)
		defer cancel()
	}

	reqCtx, _ := ctx.Value(dialRequestCtxKey{}).(context.Context)
	if reqCtx != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()

		// Abort the dial in flight once the request is done.
		stop := context.AfterFunc(reqCtx, cancel)
		defer stop()
	}

	return (&net.Dialer{}).DialContext(ctx, network, addr)
}
