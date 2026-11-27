package socket

import (
	"context"
	"fmt"
	"os"
	"time"
)

const (
	waitInterval              = 10 * time.Millisecond
	defaultWaitTimeoutSeconds = 300
)

// Wait waits for the given file to exist.
func Wait(ctx context.Context, socketPath string) error {
	timeoutSeconds := waitTimeoutSeconds(ctx)

	// KASandbox: bound wait via SOCKET_WAIT_TIMEOUT_SECONDS (default 300s),
	// independent of short caller deadlines.
	ctx, cancel := waitContext(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	if done, err := waitInotify(ctx, socketPath); done {
		return err
	}

	ticker := time.NewTicker(waitInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("cancelled wait for socket '%s': %w, cause: %w", socketPath, ctx.Err(), context.Cause(ctx))
		case <-ticker.C:
			if _, err := os.Stat(socketPath); err != nil {
				continue
			}

			return nil
		}
	}
}
