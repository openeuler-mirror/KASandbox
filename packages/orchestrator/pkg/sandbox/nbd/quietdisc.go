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

// E2B_NBD_QUIET_DISCONNECT=1 keeps the server end of each NBD socket pair open
// when the device is quiesced and closes it in Teardown, once the kernel has
// been asked to disconnect the device.
//
// Quiesce closes the server ends before any disconnect is requested. The
// kernel's receive worker then reads end-of-file on a connection nobody asked
// to drop and logs "Receive control failed (result -32)", and the disconnect
// that follows cannot send its NBD_CMD_DISC and logs "Send disconnect failed
// -32": two error-level lines for every device released. At the default
// console log level error lines go to the console, which is written
// synchronously, record by record with interrupts off, by whichever thread
// calls printk next while a backlog remains. On Kunpeng 950 the lines of a
// batch of 100 pauses kept the next nbd netlink call - often a connect, which
// prints the capacity change - writing the serial console for about a second
// while it held genl_mutex, so every other NBD connect and disconnect waited,
// and so did the RCU expedited grace periods behind them, as the printing CPU
// passed no quiescent state.
//
// With the server end left open, the handlers are stopped by a read deadline
// in the past instead of the close: the backend still sees no request after
// Quiesce, the kernel's NBD_CMD_DISC is still accepted by the socket, and the
// receive worker sees the connection go only after the disconnect is
// requested, so neither line is logged.
var quietDisconnect = os.Getenv("E2B_NBD_QUIET_DISCONNECT") == "1"

// quietDisconnectGrace bounds how long a disconnect may run while the server
// ends are kept open. Nothing reads them after Quiesce, so requests the kernel
// sends meanwhile pile up in the socket; should they fill it, the kernel would
// block sending NBD_CMD_DISC while it holds genl_mutex. Closing the ends then
// fails those sends at once, as it does without quiet disconnect.
const quietDisconnectGrace = 2 * time.Second

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// stopServing stops the handlers reading from the server ends in conns. With
// quiet, an end that takes a read deadline gets one in the past, which fails
// the read in progress and every later one, and is returned in kept for the
// caller to close after the disconnect; every other end is closed, as all of
// them are without quiet.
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

// close closes the ends once; later calls wait for the first and return its
// errors.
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
