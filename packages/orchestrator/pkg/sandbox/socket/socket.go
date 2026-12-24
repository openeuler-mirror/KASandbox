package socket

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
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
	recheckInterval           = time.Second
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

// waitInotify waits with inotify under E2B_VMM_DIRECT_HELPER; done is false when inotify cannot be
// used, and Wait then polls.
func waitInotify(ctx context.Context, socketPath string) (bool, error) {
	if !env.SwitchOn("E2B_VMM_DIRECT_HELPER") {
		return false, nil
	}
	err := created.wait(ctx, socketPath)
	if errors.Is(err, errNoNotify) {
		fallback.Note(ctx, "socket.inotify", "unavailable")

		return false, err
	}

	return true, err
}

// watcher wakes the waits when something is created in a directory they watch. The process has one, as the inotify
// instances are limited per user (fs.inotify.max_user_instances, 128 by default), a limit the kubelet and systemd share,
// and every start waits for two sockets at a time.
type watcher struct {
	mu      sync.Mutex
	fd      int
	changed chan struct{} // closed and replaced at every event; nil before the first wait
	err     error         // why reading the events ended; the waits poll from then on
}

var created watcher

func (w *watcher) add(dir string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.changed == nil {
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		if err != nil {
			return err
		}
		w.fd, w.changed = fd, make(chan struct{})
		// A non-blocking fd goes through the runtime poller: the read parks a goroutine, not a thread.
		go w.read(os.NewFile(uintptr(fd), "inotify"))
	}
	if w.err != nil {
		return w.err
	}
	// A directory watched already keeps its watch.
	_, err := unix.InotifyAddWatch(w.fd, dir, unix.IN_CREATE|unix.IN_MOVED_TO)

	return err
}

// read wakes the waits at every event, whatever it is about: each checks its own file.
func (w *watcher) read(f *os.File) {
	buf := make([]byte, 64*(unix.SizeofInotifyEvent+unix.NAME_MAX+1))
	for {
		_, err := f.Read(buf)
		w.mu.Lock()
		close(w.changed)
		w.changed, w.err = make(chan struct{}), err
		if err != nil {
			f.Close()
		}
		w.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (w *watcher) next() (<-chan struct{}, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.changed, w.err
}

func (w *watcher) wait(ctx context.Context, path string) error {
	if err := w.add(filepath.Dir(path)); err != nil {
		return errNoNotify
	}
	// Should an event be missed, as when the directory is replaced, the file is still found.
	recheck := time.NewTicker(recheckInterval)
	defer recheck.Stop()
	for {
		changed, err := w.next()
		if err != nil {
			return errNoNotify
		}
		// Checked after taking the channel, which a file created since then closes.
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-changed:
		case <-recheck.C:
		case <-ctx.Done():
			return fmt.Errorf("cancelled wait for socket '%s': %w, cause: %w", path, ctx.Err(), context.Cause(ctx))
		}
	}
}
