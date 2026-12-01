package socket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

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

// errNoNotify makes Wait fall back to polling.
var errNoNotify = errors.New("inotify unavailable")

var badWaitTimeout sync.Once

// Wait waits for the given file to exist.
func Wait(ctx context.Context, socketPath string) error {
	// A bad value falls back to the default: failing here would fail every
	// start on a node that otherwise looks healthy.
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

	// An explicit cancellation still ends the wait, for example when the
	// process that should create the socket has already exited.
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

// waitInotify waits with SOCKET_WAIT_MODE=inotify: it returns as soon as the
// file is created in its directory instead of on the next 10ms poll. done is
// false when inotify cannot be used, and Wait polls.
func waitInotify(ctx context.Context, socketPath string) (bool, error) {
	if os.Getenv("SOCKET_WAIT_MODE") != "inotify" {
		return false, nil
	}
	err := waitCreated(ctx, socketPath)
	if errors.Is(err, errNoNotify) {
		fallback.Note(ctx, "socket.inotify", "unavailable")

		return false, err
	}

	return true, err
}

// waitCreated watches the directory of path and returns once path exists.
func waitCreated(ctx context.Context, path string) error {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return errNoNotify
	}
	// A non-blocking fd goes through the runtime poller, so Read parks the
	// goroutine instead of an OS thread and honours the read deadline.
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

	name := []byte(filepath.Base(path))
	buf := make([]byte, 64*(unix.SizeofInotifyEvent+unix.NAME_MAX+1))
	for {
		n, err := f.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("cancelled wait for socket '%s': %w, cause: %w", path, ctx.Err(), context.Cause(ctx))
			}

			return errNoNotify
		}

		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
			end := off + unix.SizeofInotifyEvent + int(ev.Len)
			if end > n {
				break
			}
			if bytes.Equal(bytes.TrimRight(buf[off+unix.SizeofInotifyEvent:end], "\x00"), name) {
				return nil
			}
			off = end
		}

		// Queue overflow or an event for another file: check directly.
		if _, err := os.Stat(path); err == nil {
			return nil
		}
	}
}
