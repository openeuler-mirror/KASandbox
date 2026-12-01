//go:build linux

package fc

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
)

// StartExitError reports that the Firecracker process, or the launch helper
// that execs it, failed by itself while the sandbox was starting, before the
// VM ran, in a way a new start may not repeat: killed by a signal other than
// the SIGTERM and SIGKILL a stop sends (a Firecracker panic aborts with
// SIGABRT), or unable to create a thread, as its output or the error of a
// Firecracker API call says (Firecracker then exits with a status, often
// after our stop already reached it). Any other exit status, such as that of
// a restore that would fail the same way again, and an exit caused by our own
// cancellation, a timeout or a stop are never reported as one, so the caller
// may retry the whole start.
type StartExitError struct {
	// State is the wait status of the process, or nil when its exit had not
	// been recorded.
	State *os.ProcessState
	// Output is the tail of what the process wrote to stdout and stderr during
	// the start, such as the panic message or the Go runtime's fatal error.
	Output string

	err error
}

func (e *StartExitError) Error() string {
	if e.err == nil {
		return "fc process exited during start: " + e.Reason()
	}

	return e.err.Error()
}

func (e *StartExitError) Unwrap() error { return e.err }

// Reason is the exit status or the signal, such as "signal: aborted (core dumped)".
func (e *StartExitError) Reason() string {
	if e.State == nil {
		return "unknown"
	}

	return e.State.String()
}

// exitedByItself reports whether a process that ended with status did so on
// its own. SIGTERM and SIGKILL never count: besides a stop they come from the
// exec context's cancellation, a cgroup kill or the OOM killer, which cannot be
// told apart here. An exit status counts only with threadFailure, when the
// process said that it could not create a thread: Firecracker exits with a
// status on any failed API call that ends the start, most of which fail the
// same way again, and a process may exit with one on SIGTERM.
func exitedByItself(status syscall.WaitStatus, threadFailure bool) bool {
	switch {
	case status.Signaled():
		return status.Signal() != syscall.SIGTERM && status.Signal() != syscall.SIGKILL
	case status.Exited():
		return threadFailure
	default:
		return false
	}
}

// threadCreateFailed reports whether text, the output of the process or the
// error of a Firecracker API call, says on one line that a thread could not be
// created: the panic of a Firecracker that cannot spawn its API thread, a
// restore that cannot spawn a vCPU thread ("Failed to spawn vCPU thread:
// Resource temporarily unavailable (os error 11)"), or the Go runtime of the
// launch helper ("failed to create new OS thread"). On a host short of threads
// or memory for a moment, a new start may succeed.
func threadCreateFailed(text string) bool {
	for line := range strings.Lines(text) {
		if strings.Contains(line, "API thread spawn failed") ||
			strings.Contains(line, "failed to create new OS thread") {
			return true
		}

		if !strings.Contains(line, "spawn") {
			continue
		}
		for _, cause := range []string{"os error 11", "os error 12", "Resource temporarily unavailable", "Cannot allocate memory"} {
			if strings.Contains(line, cause) {
				return true
			}
		}
	}

	return false
}

// recordStartExit returns the cause to end the start with for a process that
// ended with waitErr: a StartExitError wrapping cause when it exited by itself
// during start, which is also kept for finishStart. Call it before Exit is
// set, so that whoever saw the exit also sees it.
func (p *Process) recordStartExit(waitErr, cause error) error {
	if p.startDone.Load() {
		return cause
	}

	// Only the process's own status says why it ended; any other wait error
	// (the exec context, copying its output) does not.
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return cause
	}

	state := p.processState()
	if state == nil {
		return cause
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok || !exitedByItself(status, threadCreateFailed(p.startOutput.String())) {
		return cause
	}

	startExit := &StartExitError{State: state, Output: p.startOutput.String(), err: cause}
	p.startExit.Store(startExit)

	return startExit
}

// finishStart ends the start of the process and returns its error. On
// success, or once the VM runs, it drops the start output, and an exit from
// then on is no failed start. On a failure before the VM ran it attaches the
// StartExitError of a process that exited by itself, unless err already
// carries it: an API call that met the dead process fails with a connection
// error that does not tell why. Every failure path stops the process first,
// so its exit, if any, has been recorded by then. With no such exit, a
// failure that err or the output reports as a thread that could not be
// created is wrapped in a StartExitError: Firecracker answers a restore that
// cannot spawn a vCPU thread with that error and then exits with a status,
// usually after the stop of the failure path reached it.
func (p *Process) finishStart(err error, vmRunning bool) error {
	if err == nil || vmRunning {
		p.startDone.Store(true)
		p.startOutput.drop()

		return err
	}

	startExit := p.startExit.Load()
	if startExit == nil {
		output := p.startOutput.String()
		if threadCreateFailed(err.Error()) || threadCreateFailed(output) {
			// The wrapper keeps the text of err.
			return &StartExitError{State: p.exitState(), Output: output, err: err}
		}

		return err
	}

	var carried *StartExitError
	if errors.As(err, &carried) {
		return err
	}

	return errors.Join(err, startExit)
}

// exitState returns the wait status of the process once its exit has been
// recorded, else nil.
func (p *Process) exitState() *os.ProcessState {
	select {
	case <-p.exit.Done():
		return p.processState()
	default:
		return nil
	}
}

// startOutputMax bounds the start output kept for a StartExitError: enough for
// a Firecracker panic or a Go runtime fatal error with its stack.
const startOutputMax = 4 << 10

// outputTail keeps the last startOutputMax bytes written to it until drop.
type outputTail struct {
	mu      sync.Mutex
	buf     []byte
	dropped bool
}

func (t *outputTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.dropped {
		return len(p), nil
	}

	if len(p) >= startOutputMax {
		t.buf = append(t.buf[:0], p[len(p)-startOutputMax:]...)

		return len(p), nil
	}

	if over := len(t.buf) + len(p) - startOutputMax; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)

	return len(p), nil
}

func (t *outputTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return string(t.buf)
}

// drop frees the output and ignores what is written from then on.
func (t *outputTail) drop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.dropped = true
	t.buf = nil
}
