//go:build linux

package network

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// silentKeeper is a keeper whose end of the socket is non-blocking, as a
// started one, and whose peer never answers.
func silentKeeper(t *testing.T) *tapKeeper {
	t.Helper()

	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, unix.SetNonblock(sp[0], true))
	k := &tapKeeper{conn: os.NewFile(uintptr(sp[0]), "tap-keeper")}
	k.alive.Store(true)
	t.Cleanup(func() {
		k.conn.Close()
		unix.Close(sp[1])
	})

	return k
}

// withKeeperRestart runs the keeper restart on fake keepers with a short
// backoff and puts the package state back after the test.
func withKeeperRestart(t *testing.T, start func(context.Context, string) (*tapKeeper, bool, error)) {
	t.Helper()

	savedKeeper, savedStart, savedBase := keeper.Load(), startTapKeeperFunc, keeperRestartBase
	keeperRestart.mu.Lock()
	savedFails, savedRetry, savedPermanent, savedStarted := keeperRestart.fails, keeperRestart.retryAt, keeperRestart.permanent, keeperRestart.startedAt
	keeperRestart.fails, keeperRestart.retryAt, keeperRestart.permanent, keeperRestart.startedAt = 0, time.Time{}, false, time.Time{}
	keeperRestart.mu.Unlock()
	helper := "fc-netns-exec"
	keeperRestart.helper.Store(&helper)
	startTapKeeperFunc, keeperRestartBase = start, 100*time.Millisecond
	t.Cleanup(func() {
		keeper.Store(savedKeeper)
		keeperRestart.helper.Store(nil)
		startTapKeeperFunc, keeperRestartBase = savedStart, savedBase
		keeperRestart.mu.Lock()
		keeperRestart.fails, keeperRestart.retryAt, keeperRestart.permanent, keeperRestart.startedAt = savedFails, savedRetry, savedPermanent, savedStarted
		keeperRestart.mu.Unlock()
	})
}

// A queue held by another keeper than the running one is not held: its number
// means nothing in this keeper.
//
//nolint:paralleltest // replaces the package's keeper
func TestHeldQueueBelongsToItsKeeper(t *testing.T) {
	old, current := silentKeeper(t), silentKeeper(t)
	saved := keeper.Load()
	keeper.Store(current)
	t.Cleanup(func() { keeper.Store(saved) })

	s := newTestSlot(1)
	s.tap.fd, s.tap.owner = 7, old
	require.False(t, s.HoldsTapQueue())
	require.Nil(t, s.TakeTapQueue())

	s.tap.owner = current
	require.True(t, s.HoldsTapQueue())

	current.alive.Store(false)
	require.False(t, s.HoldsTapQueue(), "a keeper that is gone holds nothing")
}

// A keeper that does not answer within keeperRequestTimeout is killed, and
// later requests do not reach it.
//
//nolint:paralleltest // replaces keeperRequestTimeout
func TestKeeperRequestTimesOut(t *testing.T) {
	saved := keeperRequestTimeout
	keeperRequestTimeout = 50 * time.Millisecond
	t.Cleanup(func() { keeperRequestTimeout = saved })

	k := silentKeeper(t)
	start := time.Now()
	_, err := k.request("C 1")
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Less(t, time.Since(start), 5*time.Second)
	require.False(t, k.alive.Load(), "a keeper that did not answer is dead")

	require.ErrorIs(t, silentKeeper(t).pass(0), os.ErrDeadlineExceeded, "the hand-off has a deadline too")
}

//nolint:paralleltest // replaces the package's keeper and its restart
func TestKeeperIsStartedAgainAfterABackoff(t *testing.T) {
	var made []*tapKeeper
	withKeeperRestart(t, func(context.Context, string) (*tapKeeper, bool, error) {
		k := silentKeeper(t)
		made = append(made, k)

		return k, false, nil
	})

	gone := silentKeeper(t)
	gone.alive.Store(false)
	keeper.Store(gone)

	first := activeKeeper()
	require.NotNil(t, first, "a keeper that is gone is started again")
	require.Len(t, made, 1)
	require.Same(t, first, activeKeeper())

	first.alive.Store(false)
	keeperExited(first, errors.New("signal: killed"))
	require.Nil(t, activeKeeper(), "not within the backoff")
	require.Len(t, made, 1)

	time.Sleep(150 * time.Millisecond)
	second := activeKeeper()
	require.NotNil(t, second)
	require.NotSame(t, first, second)
	require.Len(t, made, 2)
}

//nolint:paralleltest // replaces the package's keeper and its restart
func TestKeeperThatCannotWorkIsNotStartedAgain(t *testing.T) {
	starts := 0
	withKeeperRestart(t, func(context.Context, string) (*tapKeeper, bool, error) {
		starts++

		return nil, true, errors.New("tap keeper: pidfd_getfd unavailable")
	})
	keeper.Store(nil)

	require.Nil(t, activeKeeper())
	require.Equal(t, 1, starts)
	keeperRestart.mu.Lock()
	keeperRestart.retryAt = time.Time{}
	keeperRestart.mu.Unlock()
	require.Nil(t, activeKeeper())
	require.Equal(t, 1, starts, "a failure for good is not tried again")
}

// Without the switch, no keeper is ever started.
//
//nolint:paralleltest // reads the package's keeper
func TestNoKeeperWithoutTheSwitch(t *testing.T) {
	require.Nil(t, keeperRestart.helper.Load())
	require.Nil(t, restartKeeper(nil))
	require.Equal(t, time.Second, keeperBackoff(1))
	require.Equal(t, keeperRestartMax, keeperBackoff(40))
}
