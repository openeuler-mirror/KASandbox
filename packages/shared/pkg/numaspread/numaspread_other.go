//go:build !linux

package numaspread

import "context"

// HomeFor names no node: spreading needs the Linux CPU affinity calls.
func HomeFor(string) Home { return Home{} }

// Spreading names no node outside Linux.
func Spreading(context.Context) (int, bool) { return 0, false }

// Pin does nothing outside Linux.
func Pin(context.Context) (unpin func()) { return noop }

// Prefer does nothing outside Linux.
func Prefer(context.Context) (undo func()) { return noop }
