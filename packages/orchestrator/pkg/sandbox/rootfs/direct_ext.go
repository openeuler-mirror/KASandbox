//go:build linux

package rootfs

import (
	"context"
)

// SetExitWait sets the FC exit gate to wait for before the close
// (E2B_PAUSE_DEFER_FC_EXIT): FC writes this file directly, so the close must
// wait for it to exit.
func (o *DirectProvider) SetExitWait(wait func(context.Context)) {
	o.exitWait = wait
}
