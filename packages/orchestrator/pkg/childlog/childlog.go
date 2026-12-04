// Package childlog passes the output of the orchestrator's long-lived helper processes (the fc spawners, the tap
// keeper) into its own log. A helper must not write to the orchestrator's stdout and stderr directly: under nomad
// those are the task's log FIFO, and a helper that lets go of it only after the orchestrator exited can make nomad's
// logmon stop reading it for the next run, whose logging then blocks once the pipe is full.
package childlog

import (
	"bytes"
	"context"
	"sync"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// MaxLine bounds one logged line; the rest of a longer line is dropped.
const MaxLine = 4096

// Writer logs each line written to it, with the component field. Set it as both Stdout and Stderr of an exec.Cmd:
// the command then gets one pipe, read by exec until the helper and its copies close it. Close logs a last line
// without a newline. A Writer is safe for concurrent use.
type Writer struct {
	component string

	mu  sync.Mutex
	buf []byte
	cut bool // the current line reached MaxLine; its rest is dropped
}

// New returns a Writer for the helper named component.
func New(component string) *Writer {
	return &Writer{component: component}
}

// Write logs every complete line in p and keeps a trailing partial line for the next Write or Close.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if !w.cut {
			if room := MaxLine - len(w.buf); len(chunk) > room {
				w.buf = append(w.buf, chunk[:room]...)
				w.cut = true
			} else {
				w.buf = append(w.buf, chunk...)
			}
		}
		if i < 0 {
			break
		}
		w.flushLocked()
		p = p[i+1:]
	}

	return n, nil
}

// Close logs the partial line left, if any.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushLocked()

	return nil
}

func (w *Writer) flushLocked() {
	if len(w.buf) > 0 {
		fields := []zap.Field{zap.String("component", w.component)}
		if w.cut {
			fields = append(fields, zap.Bool("truncated", true))
		}
		logger.L().Info(context.Background(), string(w.buf), fields...)
	}
	w.buf = w.buf[:0]
	w.cut = false
}
