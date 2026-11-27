package checkpoint

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
)

// requestReadTimeout bounds reading a request's body, which a client sends
// right behind the headers. A variable so tests can shorten it.
var requestReadTimeout = 30 * time.Second

// readRequestBody reads the body of a request that takes one, before the
// handler takes any lock, and answers the client itself when that fails.
//
// The proxy sets no read timeouts, as everything else it serves is streamed
// through to the sandbox, so neither the size nor the pace of a body is
// bounded unless it is bounded here. Unbounded, an endless body would grow the
// heap without limit; read inside the handlers, a trickled one would hold the
// sandbox's update and checkpoint locks (create, restore) or its store lock
// (delete) for as long as it lasted.
func readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(requestReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, writeError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("failed to read request: %s", err))
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		// The deadline stays in place: once the handler returns, the server
		// reads what is left of the body before it answers or closes the
		// connection, and the deadline keeps a stalled client from holding
		// that up too.
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, writeError(w, http.StatusRequestEntityTooLarge, "resource_exhausted", fmt.Sprintf("request is larger than %d bytes", maxRequestBody))
		}

		return nil, writeError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("failed to read request: %s", err))
	}

	// The whole body is in; disarm the deadline, as the rest of the call can
	// take longer. Without a body net/http is already reading the connection
	// to notice the client going away, and the deadline would fail that read
	// and cancel the request's context.
	_ = rc.SetReadDeadline(time.Time{})

	return body, nil
}

const (
	// envdAccessTokenHeader is the header envd reads its access token from.
	envdAccessTokenHeader = "X-Access-Token"

	// maxRequestBody bounds the body of a request that takes one. Create,
	// restore and delete carry a single short string, a checkpoint name or a
	// store-generated ID, so no client comes anywhere near it.
	maxRequestBody = 64 << 10
)

// authorizeWithEnvd is authorize plus the envd access token: the checkpoint
// RPCs pause the VM and roll it back, control operations like envd's own API,
// so they take the envd access token the same way. The health probe stays
// open, as it is on envd.
func authorizeWithEnvd(r *http.Request, sbx *sandbox.Sandbox) error {
	if err := authorize(r, sbx); err != nil {
		return err
	}
	if r.URL.Path == healthRoute {
		return nil
	}
	if token := sbx.Config.Envd.AccessToken; token != nil && *token != "" {
		raw := r.Header.Get(envdAccessTokenHeader)
		if subtle.ConstantTimeCompare([]byte(raw), []byte(*token)) != 1 {
			return fmt.Errorf("invalid or missing access token")
		}
	}

	return nil
}
