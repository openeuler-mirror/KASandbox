//go:build linux

package nbd

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
)

// quietDisconnect keeps the server ends open until the disconnect is requested, so the kernel logs no error for it.
var quietDisconnect = os.Getenv("E2B_NBD_QUIET_DISCONNECT") == "1"

// quietDisconnectGrace bounds a disconnect with kept server ends: unread requests may fill the socket, and the kernel
// would then block sending NBD_CMD_DISC under genl_mutex. Closing the ends fails those sends at once.
const quietDisconnectGrace = 2 * time.Second

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// stopServing closes the server ends; with quiet, an end that takes a read deadline gets one in the past instead,
// failing every read, and is returned in kept for the caller to close after the disconnect.
func stopServing(conns []io.Closer, quiet bool) (kept *keptEnds, errs []error) {
	var keep []io.Closer
	for _, c := range conns {
		if quiet {
			if rd, ok := c.(readDeadliner); ok && rd.SetReadDeadline(time.Unix(1, 0)) == nil {
				keep = append(keep, c)

				continue
			}
			// Closed now: the kernel logs the disconnect of this socket.
			fallback.Note(nil, "nbd.quiet_disconnect", "deadline") //nolint:staticcheck // no ctx here
		}
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("error closing server pair: %w", err))
		}
	}
	if len(keep) == 0 {
		return nil, errs
	}

	return &keptEnds{conns: keep}, errs
}

// keptEnds are the server ends Quiesce left open. A nil *keptEnds holds none.
type keptEnds struct {
	once  sync.Once
	conns []io.Closer
	errs  []error
}

// close closes the ends once; later calls wait for the first and return its errors.
func (k *keptEnds) close() []error {
	if k == nil {
		return nil
	}
	k.once.Do(func() {
		for _, c := range k.conns {
			if err := c.Close(); err != nil {
				k.errs = append(k.errs, fmt.Errorf("error closing server pair: %w", err))
			}
		}
	})

	return k.errs
}

// guard closes the ends if stop is not called within grace.
func (k *keptEnds) guard(grace time.Duration) (stop func()) {
	if k == nil {
		return func() {}
	}
	t := time.AfterFunc(grace, func() { k.close() })

	return func() { t.Stop() }
}
