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

// StartExitError reports that Firecracker, or the helper that execs it, failed by itself before the VM ran in a way a
// new start may not repeat: killed by a signal other than the SIGTERM and SIGKILL of a stop, or unable to create a
// thread. The caller may retry the whole start; any other exit, such as a restore that fails the same way again, is
// never one.
type StartExitError struct {
	// State is the wait status of the process, or nil when its exit had not been recorded.
	State *os.ProcessState
	// Output is the tail of the process output during the start, such as a panic message.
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

// exitedByItself reports whether a process that ended with status did so on its own. SIGTERM and SIGKILL never count:
// a stop, a cgroup kill and the OOM killer cannot be told apart. An exit status counts only with threadFailure, since
// Firecracker exits with one on any failed API call, most of which fail the same way again.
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

// threadCreateFailed reports whether text, process output or a Firecracker API error, says on one line that a thread
// could not be created (Firecracker's API or vCPU thread, the helper's Go runtime); a new start may then succeed.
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

// recordStartExit returns the cause to end the start with: a StartExitError wrapping cause, also kept for finishStart,
// when the process exited by itself during start. Call it before Exit is set, so that whoever saw the exit sees it.
func (p *Process) recordStartExit(waitErr, cause error) error {
	if p.startDone.Load() {
		return cause
	}
	// Only the process's own status says why it ended, not another wait error such as copying its output.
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

// finishStart ends the start and returns its error; once the VM runs, an exit is no failed start. A failure before
// gets the StartExitError of a process that exited by itself, recorded by then since every failure path stops the
// process first; an API call that met the dead process only reports a connection error. Without one, a failure that
// err or the output reports as a thread that could not be created is wrapped in a StartExitError.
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

// exitState returns the wait status of the process once its exit is recorded, else nil.
func (p *Process) exitState() *os.ProcessState {
	select {
	case <-p.exit.Done():
		return p.processState()
	default:
		return nil
	}
}

// startOutputMax holds a Firecracker panic or a Go runtime fatal error with its stack.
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
