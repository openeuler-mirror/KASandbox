package socket

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

const (
	waitInterval              = 10 * time.Millisecond
	defaultWaitTimeoutSeconds = 300
)

var errNoNotify = errors.New("inotify unavailable")

var badWaitTimeout sync.Once

// Wait waits for the given file to exist.
func Wait(ctx context.Context, socketPath string) error {
	// A bad value falls back to the default: failing here would fail every start on an otherwise healthy node.
	timeoutSeconds, err := env.GetEnvAsInt("SOCKET_WAIT_TIMEOUT_SECONDS", defaultWaitTimeoutSeconds)
	if err != nil || timeoutSeconds <= 0 || int64(timeoutSeconds) > int64(math.MaxInt64/time.Second) {
		badWaitTimeout.Do(func() {
			logger.L().Warn(ctx, "invalid SOCKET_WAIT_TIMEOUT_SECONDS, using the default",
				zap.String("value", os.Getenv("SOCKET_WAIT_TIMEOUT_SECONDS")), zap.Int("seconds", defaultWaitTimeoutSeconds))
		})
		timeoutSeconds = defaultWaitTimeoutSeconds
	}

	// KASandbox: bound wait via SOCKET_WAIT_TIMEOUT_SECONDS (default 300s),
	// independent of short caller deadlines.
	caller := ctx
	ctx, cancelWait := context.WithCancelCause(context.Background())
	defer cancelWait(nil)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	// An explicit cancellation still ends the wait, e.g. when the process that should create the socket has exited.
	stop := context.AfterFunc(caller, func() {
		if !errors.Is(caller.Err(), context.DeadlineExceeded) {
			cancelWait(context.Cause(caller))
		}
	})
	defer stop()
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

// waitInotify waits with inotify under E2B_VMM_DIRECT_HELPER (1, true, yes, on); done is false when inotify cannot be
// used, and Wait then polls.
func waitInotify(ctx context.Context, socketPath string) (bool, error) {
	on := strings.ToLower(strings.TrimSpace(os.Getenv("E2B_VMM_DIRECT_HELPER")))
	if !slices.Contains([]string{"1", "true", "yes", "on"}, on) {
		return false, nil
	}
	err := waitCreated(ctx, socketPath)
	if errors.Is(err, errNoNotify) {
		fallback.Note(ctx, "socket.inotify", "unavailable")

		return false, err
	}

	return true, err
}

func waitCreated(ctx context.Context, path string) error {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return errNoNotify
	}
	// A non-blocking fd goes through the runtime poller: Read parks the goroutine and honours the read deadline.
	f := os.NewFile(uintptr(fd), "inotify")
	defer f.Close()
	if _, err := unix.InotifyAddWatch(fd, filepath.Dir(path), unix.IN_CREATE|unix.IN_MOVED_TO); err != nil {
		return errNoNotify
	}
	// The file may have been created before the watch was added.
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	stop := context.AfterFunc(ctx, func() { _ = f.SetReadDeadline(time.Now()) })
	defer stop()
	buf := make([]byte, 64*(unix.SizeofInotifyEvent+unix.NAME_MAX+1))
	for {
		if _, err := f.Read(buf); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("cancelled wait for socket '%s': %w, cause: %w", path, ctx.Err(), context.Cause(ctx))
			}

			return errNoNotify
		}
		// Any event, for this file, another one or a queue overflow: check the file itself.
		if _, err := os.Stat(path); err == nil {
			return nil
		}
	}
}
