package fc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
)

const (
	// acceptTimeout bounds the wait for the API socket to accept connections.
	acceptTimeout = 10 * time.Second
	// acceptRetryInterval is the pause after a refused connection.
	acceptRetryInterval = time.Millisecond
)

// waitSocketAccepting returns once the Unix socket at path accepts connections.
// Firecracker creates the socket file when it binds and listens a moment later;
// a request sent in between is refused, so the file alone is not enough to send
// the first API call.
func waitSocketAccepting(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, acceptTimeout)
	defer cancel()

	var d net.Dialer
	for {
		conn, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			return conn.Close()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("dial fc api socket: %w", err)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("fc api socket does not accept connections: %w", context.Cause(ctx))
		case <-time.After(acceptRetryInterval):
		}
	}
}
