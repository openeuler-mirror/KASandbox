//go:build linux

package fc

import (
	"errors"
	"fmt"
	"os"
	"time"

	"go.uber.org/zap"
)

// spawnerSendTimeout bounds the send of a request to a spawner. A SOCK_SEQPACKET
// socket a spawner does not read for that long belongs to a stuck spawner,
// which is killed; the request was not sent and starts from the orchestrator.
const spawnerSendTimeout = 5 * time.Second

// A spawner that is gone, or failed to start, is started again on the first
// start after spawnerBackoff(failures) has passed; until then the starts take
// the other spawners, or start from the orchestrator. A spawner that has run
// for spawnerStableAfter clears its failures. They used to be started once:
// a failed start was cached for the life of the process, and a spawner that
// died stayed in the turn, so every start that came to it fell back, and only
// the first fallback was ever logged.
var (
	spawnerRestartBase = time.Second
	spawnerRestartMax  = time.Minute
	spawnerStableAfter = time.Minute

	// startSpawnerFunc is startSpawner; tests replace it.
	startSpawnerFunc = startSpawner
)

var errSpawnerRequest = errors.New("fc spawner: request too large")

type spawnerSlot struct {
	client  *spawnerClient
	fails   int
	retryAt time.Time
	lastErr error
}

func spawnerBackoff(fails int) time.Duration {
	return min(spawnerRestartBase<<min(fails-1, 10), spawnerRestartMax)
}

// getSpawner returns the next spawner in turn that runs, starting the spawner
// of a place that has none and whose backoff has passed.
func getSpawner() (*spawnerClient, error) {
	n := max(fcSpawners, 1)

	spawner.mu.Lock()
	defer spawner.mu.Unlock()
	if len(spawner.slots) != n {
		spawner.slots = make([]spawnerSlot, n)
	}

	now := time.Now()
	first := int(spawner.next.Add(1) % uint64(n))
	var lastErr error
	for i := range n {
		place := (first + i) % n
		sl := &spawner.slots[place]
		if c := sl.client; c != nil {
			dead, why := c.deadState()
			if !dead {
				if sl.fails > 0 && !c.started.IsZero() && now.Sub(c.started) >= spawnerStableAfter {
					sl.fails = 0
				}

				return c, nil
			}
			sl.client = nil
			sl.fails++
			sl.retryAt = now.Add(spawnerBackoff(sl.fails))
			sl.lastErr = why
			zap.L().Warn("fc spawner gone, starting it again after a backoff",
				zap.Int("place", place), zap.Duration("backoff", spawnerBackoff(sl.fails)), zap.Error(why))
		}
		if now.Before(sl.retryAt) {
			lastErr = errors.Join(errSpawnerGone, sl.lastErr)

			continue
		}
		c, err := startSpawnerFunc()
		if err != nil {
			sl.fails++
			sl.retryAt = now.Add(spawnerBackoff(sl.fails))
			sl.lastErr = err
			lastErr = err
			zap.L().Warn("start fc spawner", zap.Int("place", place), zap.Duration("retry_in", spawnerBackoff(sl.fails)), zap.Error(err))

			continue
		}
		sl.client = c

		return c, nil
	}
	if lastErr == nil {
		lastErr = errSpawnerGone
	}

	return nil, lastErr
}

// deadState reports whether the client is done, and why.
func (s *spawnerClient) deadState() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dead, s.deadErr
}

// kill ends a stuck spawner: its pending requests fail, and the process is
// killed, which spawnerExited then reaps.
func (s *spawnerClient) kill(reason string) {
	zap.L().Warn("killing a stuck fc spawner", zap.String("reason", reason))
	s.fail(fmt.Errorf("fc spawner %s", reason))
	if s.proc != nil {
		_ = s.proc.Kill()
	}
}

// spawnerFallbackReason is the reason a start fell back to cmd.Start, for
// the fallback counter.
func spawnerFallbackReason(err error) string {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "stuck"
	case errors.Is(err, errSpawnerRequest):
		return "request"
	case errors.Is(err, errSpawnerGone):
		return "gone"
	default:
		return "unavailable"
	}
}

// liveSpawners counts the spawners that run.
func liveSpawners() int64 {
	spawner.mu.Lock()
	defer spawner.mu.Unlock()

	var n int64
	for _, sl := range spawner.slots {
		if sl.client != nil {
			if dead, _ := sl.client.deadState(); !dead {
				n++
			}
		}
	}

	return n
}
