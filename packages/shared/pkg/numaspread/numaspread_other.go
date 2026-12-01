//go:build !linux

package numaspread

import "context"

func HomeFor(string) Home { return Home{} }

func Spreading(context.Context) (int, bool) { return 0, false }

func Pin(context.Context) (unpin func()) { return noop }

func Prefer(context.Context) (undo func()) { return noop }
