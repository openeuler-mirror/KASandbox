package socket

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

const (
	waitInterval              = 10 * time.Millisecond
	fastWaitInterval          = 2 * time.Millisecond
	fastWaitWindow            = 100 * time.Millisecond
	defaultWaitTimeoutSeconds = 300
)

// Wait waits for the given file to exist. It checks right away, then every fastWaitInterval during the
// first fastWaitWindow (sockets usually show up within a few milliseconds), then every waitInterval.
func Wait(ctx context.Context, socketPath string) error {
	// 从环境变量获取超时时间（秒）
	timeoutSeconds, err := env.GetEnvAsInt("SOCKET_WAIT_TIMEOUT_SECONDS", defaultWaitTimeoutSeconds)
	if err != nil {
		return err
	}

	// Derive from the caller's context so that a failed or cancelled start stops the wait immediately.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	if _, err := os.Stat(socketPath); err == nil {
		return nil
	}

	start := time.Now()
	timer := time.NewTimer(fastWaitInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("cancelled wait for socket '%s': %w, cause: %w", socketPath, ctx.Err(), context.Cause(ctx))
		case <-timer.C:
			if _, err := os.Stat(socketPath); err == nil {
				return nil
			}

			next := waitInterval
			if time.Since(start) < fastWaitWindow {
				next = fastWaitInterval
			}
			timer.Reset(next)
		}
	}
}
