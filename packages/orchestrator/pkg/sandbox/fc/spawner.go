//go:build linux

package fc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
)

// fcSpawners (E2B_FC_SPAWNER) spawner processes, the orchestrator binary run again with only its control socket,
// start Firecracker with CLONE_PARENT, so the child is still the orchestrator's. A fork of the orchestrator itself
// copies a reference to each file of its large descriptor table, and the child's exec takes its mmap_lock for reading.
var fcSpawners = spawnerCount(os.Getenv("E2B_FC_SPAWNER"))

func spawnerCount(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return 0
	}

	return min(n, 16)
}

const (
	// spawnerServeEnv makes the binary run as the spawner (see init).
	spawnerServeEnv = "E2B_FC_SPAWNER_SERVE"
	// spawnerCtlFD is the control socket of the spawner (its first ExtraFile).
	spawnerCtlFD = 3
	// spawnerMaxRequest bounds one request; the environment is most of it.
	spawnerMaxRequest = 1 << 20
	// spawnerMaxFiles bounds the descriptors of one request.
	spawnerMaxFiles = 16
)

// spawnerReplyTimeout bounds the wait for a reply; a variable for the tests.
var spawnerReplyTimeout = 30 * time.Second

var errSpawnerGone = errors.New("fc spawner is not running")

type spawnRequest struct {
	ID     uint64   `json:"id"`
	Path   string   `json:"path"`
	Args   []string `json:"args"`
	Env    []string `json:"env"`
	Setsid bool     `json:"setsid"`
	Files  int      `json:"files"`
}

type spawnReply struct {
	ID  uint64 `json:"id"`
	Pid int    `json:"pid"`
	Err string `json:"err,omitempty"`
}

func init() {
	if os.Getenv(spawnerServeEnv) != "1" {
		return
	}
	os.Exit(serveSpawner(os.NewFile(spawnerCtlFD, "fc-spawner-ctl")))
}

// serveSpawner answers start requests on ctl until the orchestrator closes it.
func serveSpawner(ctl *os.File) int {
	// FileConn works on a close-on-exec copy; closing ctl keeps the inheritable fd 3 out of every child.
	c, err := net.FileConn(ctl)
	ctl.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fc-spawner: control socket: %v\n", err)

		return 2
	}
	conn, ok := c.(*net.UnixConn)
	if !ok {
		fmt.Fprintf(os.Stderr, "fc-spawner: control socket is %T\n", c)

		return 2
	}
	var wmu sync.Mutex
	buf := make([]byte, spawnerMaxRequest)
	oob := make([]byte, unix.CmsgSpace(spawnerMaxFiles*4))
	for {
		// ReadMsgUnix sets MSG_CMSG_CLOEXEC, so a received descriptor never leaks into a child forked meanwhile.
		n, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fc-spawner: read: %v\n", err)

			return 1
		}
		if n == 0 && oobn == 0 {
			// The orchestrator closed the socket.
			return 0
		}
		// The request, mostly the environment, is parsed in its own goroutine so that concurrent starts do not queue.
		files, reqErr := receivedFiles(oob[:oobn])
		if reqErr == nil && flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
			reqErr = errors.New("truncated request")
		}
		msg := append([]byte(nil), buf[:n]...)
		go func() {
			var req spawnRequest
			err := reqErr
			if err == nil {
				err = json.Unmarshal(msg, &req)
			}
			reply := spawnReply{ID: req.ID}
			if err == nil {
				reply.Pid, err = spawnChild(req, files)
			}
			for _, fd := range files {
				unix.Close(fd)
			}
			if err != nil {
				reply.Err = err.Error()
			}
			b, _ := json.Marshal(reply)
			wmu.Lock()
			_, _, werr := conn.WriteMsgUnix(b, nil, nil)
			wmu.Unlock()
			if werr != nil {
				fmt.Fprintf(os.Stderr, "fc-spawner: reply %d: %v\n", req.ID, werr)
			}
		}()
	}
}

func receivedFiles(oob []byte) ([]int, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var files []int
	for i := range msgs {
		fds, err := unix.ParseUnixRights(&msgs[i])
		if err != nil {
			continue
		}
		files = append(files, fds...)
	}

	return files, nil
}

// spawnChild forks and execs the request with the received descriptors as the child's 0, 1, 2, ... and returns its pid.
func spawnChild(req spawnRequest, files []int) (int, error) {
	if len(files) != req.Files || len(files) < 3 {
		return 0, fmt.Errorf("request for %d descriptors, received %d", req.Files, len(files))
	}
	// ForkExec reaps a child whose exec failed, but a CLONE_PARENT child is the orchestrator's and would stay a zombie
	// nobody reaps, so a path that cannot be executed is refused before forking.
	if err := unix.Access(req.Path, unix.X_OK); err != nil {
		return 0, &os.PathError{Op: "exec", Path: req.Path, Err: err}
	}
	fds := make([]uintptr, len(files))
	for i, fd := range files {
		fds[i] = uintptr(fd)
	}

	return syscall.ForkExec(req.Path, req.Args, &syscall.ProcAttr{
		Env:   req.Env,
		Files: fds,
		Sys: &syscall.SysProcAttr{
			Setsid:     req.Setsid,
			Cloneflags: syscall.CLONE_PARENT,
		},
	})
}

type spawnerClient struct {
	conn *net.UnixConn
	wmu  sync.Mutex

	mu      sync.Mutex
	pending map[uint64]chan spawnReply
	// abandoned holds the requests whose reply timed out: their start failed, so a child reported later is killed.
	abandoned map[uint64]struct{}
	dead      bool
	deadErr   error
	// readDone is closed when readReplies returns.
	readDone chan struct{}

	nextID atomic.Uint64
	// proc and started are the spawner process and its start; nil and zero on a bare connection, as in tests.
	proc    *os.Process
	started time.Time
}

// spawner is the set of spawners the starts take in turn.
var spawner struct {
	mu sync.Mutex
	// slots holds one spawner per place.
	slots    []spawnerSlot
	next     atomic.Uint64
	warnOnce sync.Once
}

// spawnerSendTimeout bounds the send of a request: a spawner that does not read for that long is stuck and killed,
// and the start, not sent, goes on from the orchestrator.
const spawnerSendTimeout = 5 * time.Second

// A spawner that is gone or failed to start is started again by the first start after spawnerBackoff(failures), and
// its failures clear once it has run for spawnerStableAfter. Until then the starts take the others or fall back.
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

// getSpawner returns the next running spawner in turn, starting one for a place whose backoff has passed.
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

func (s *spawnerClient) deadState() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dead, s.deadErr
}

func (s *spawnerClient) kill(reason string) {
	zap.L().Warn("killing a stuck fc spawner", zap.String("reason", reason))
	s.fail(fmt.Errorf("fc spawner %s", reason))
	if s.proc != nil {
		_ = s.proc.Kill()
	}
}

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

func startSpawner() (*spawnerClient, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("fc spawner socket pair: %w", err)
	}
	ours := os.NewFile(uintptr(fds[0]), "fc-spawner-ctl")
	theirs := os.NewFile(uintptr(fds[1]), "fc-spawner-ctl-child")
	defer theirs.Close()
	cmd := exec.Command("/proc/self/exe")
	cmd.Args = []string{"fc-spawner"}
	// A few Ps are enough, since a fork waits in the kernel without its P; an empty GODEBUG keeps an inherited
	// gctrace out of the orchestrator's log.
	cmd.Env = append(os.Environ(), spawnerServeEnv+"=1", "GOMAXPROCS=8", "GODEBUG=")
	cmd.ExtraFiles = []*os.File{theirs}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		ours.Close()

		return nil, fmt.Errorf("start fc spawner: %w", err)
	}
	c, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, fmt.Errorf("fc spawner control socket: %w", err)
	}
	s := newSpawnerClient(c.(*net.UnixConn))
	s.proc, s.started = cmd.Process, time.Now()
	go s.readReplies()
	go func() {
		s.spawnerExited(cmd.Wait())
	}()

	return s, nil
}

func newSpawnerClient(conn *net.UnixConn) *spawnerClient {
	return &spawnerClient{
		conn:      conn,
		pending:   make(map[uint64]chan spawnReply),
		abandoned: make(map[uint64]struct{}),
		readDone:  make(chan struct{}),
	}
}

const spawnerDrainTimeout = 5 * time.Second

// spawnerExited ends the client of a spawner that exited. Its replies still in the socket stand for children that
// run, so readReplies takes them before the rest fail.
func (s *spawnerClient) spawnerExited(err error) {
	zap.L().Warn("fc spawner exited", zap.Error(err))
	select {
	case <-s.readDone:
	case <-time.After(spawnerDrainTimeout):
	}
	s.fail(fmt.Errorf("fc spawner exited: %v", err))
	s.conn.Close()
}

func (s *spawnerClient) readReplies() {
	defer close(s.readDone)
	buf := make([]byte, 64<<10)
	for {
		n, _, _, _, err := s.conn.ReadMsgUnix(buf, nil)
		if err != nil || n == 0 {
			s.fail(fmt.Errorf("fc spawner connection closed: %v", err))

			return
		}
		var r spawnReply
		if err := json.Unmarshal(buf[:n], &r); err != nil {
			zap.L().Warn("bad reply from fc spawner", zap.Error(err))

			continue
		}
		s.mu.Lock()
		ch := s.pending[r.ID]
		delete(s.pending, r.ID)
		_, late := s.abandoned[r.ID]
		delete(s.abandoned, r.ID)
		s.mu.Unlock()
		if late {
			reapLateChild(r)

			continue
		}
		if ch != nil {
			ch <- r
		}
	}
}

// reapLateChild kills the child of a reply that came after its start gave up (spawnerReplyTimeout). Its sandbox is
// cleaned up, and nothing else would kill or reap a CLONE_PARENT child of the orchestrator.
func reapLateChild(r spawnReply) {
	if r.Err != "" || r.Pid <= 0 {
		return
	}
	zap.L().Warn("fc spawner answered after the start gave up, killing the child",
		zap.Uint64("request", r.ID), zap.Int("pid", r.Pid))
	// Not reaped yet, so the pid is still this child's; FindProcess opens a pidfd for it.
	proc, err := os.FindProcess(r.Pid)
	if err != nil {
		zap.L().Warn("find late fc spawner child", zap.Int("pid", r.Pid), zap.Error(err))

		return
	}
	_ = proc.Kill()
	go func() { _, _ = proc.Wait() }()
}

// fail fails every pending and later request with err; the children of abandoned requests are no longer found.
func (s *spawnerClient) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dead {
		s.dead = true
		s.deadErr = err
	}
	for id, ch := range s.pending {
		ch <- spawnReply{ID: id, Err: s.deadErr.Error()}
		delete(s.pending, id)
	}
	clear(s.abandoned)
}

// spawn asks the spawner to start req with files. sent reports whether the request may have reached the spawner,
// after which a failure must not fall back to a local start, which could start the chain twice.
func (s *spawnerClient) spawn(req spawnRequest, files []*os.File) (r spawnReply, sent bool, err error) {
	if len(files) > spawnerMaxFiles {
		return r, false, fmt.Errorf("%w: %d descriptors, at most %d", errSpawnerRequest, len(files), spawnerMaxFiles)
	}
	req.ID = s.nextID.Add(1)
	req.Files = len(files)
	b, err := json.Marshal(req)
	if err != nil {
		return r, false, err
	}
	if len(b) > spawnerMaxRequest {
		return r, false, fmt.Errorf("%w: %d bytes", errSpawnerRequest, len(b))
	}
	ch := make(chan spawnReply, 1)
	s.mu.Lock()
	if s.dead {
		s.mu.Unlock()

		return r, false, errSpawnerGone
	}
	s.pending[req.ID] = ch
	s.mu.Unlock()
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd())
	}
	s.wmu.Lock()
	// A SOCK_SEQPACKET message is sent whole or not at all; one not taken within spawnerSendTimeout is not sent.
	_ = s.conn.SetWriteDeadline(time.Now().Add(spawnerSendTimeout))
	_, _, err = s.conn.WriteMsgUnix(b, unix.UnixRights(fds...), nil)
	s.wmu.Unlock()
	runtime.KeepAlive(files)
	if err != nil {
		s.mu.Lock()
		delete(s.pending, req.ID)
		s.mu.Unlock()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			s.kill("did not take a request")
		}

		return r, false, fmt.Errorf("fc spawner request: %w", err)
	}
	timeout := time.NewTimer(spawnerReplyTimeout)
	defer timeout.Stop()
	select {
	case r = <-ch:
	case <-timeout.C:
		s.mu.Lock()
		if _, waiting := s.pending[req.ID]; waiting {
			// The reply, if it ever comes, is handled by readReplies.
			delete(s.pending, req.ID)
			s.abandoned[req.ID] = struct{}{}
			s.mu.Unlock()

			return r, true, errors.New("fc spawner did not answer")
		}
		s.mu.Unlock()
		// readReplies took the reply off pending as the timer fired; it is on its way into ch, so take its child.
		r = <-ch
	}
	if r.Err != "" {
		return r, true, fmt.Errorf("fc spawner: %s", r.Err)
	}

	return r, true, nil
}

// spawnedCmd is what exec.Cmd keeps after Start, for a child started through the spawner.
type spawnedCmd struct {
	proc  *os.Process
	state *os.ProcessState

	copies  sync.WaitGroup
	copyMu  sync.Mutex
	copyErr error

	stopKill func() bool
}

// startSpawned starts cmd through s as cmd.Start would: nil stdio is /dev/null, another writer gets a copied pipe,
// ExtraFiles follow from 3 and execCtx kills the child. With sent false, cmd can still be started with cmd.Start.
func startSpawned(s *spawnerClient, cmd *exec.Cmd, execCtx context.Context) (sp *spawnedCmd, sent bool, err error) {
	if cmd.Err != nil {
		return nil, false, cmd.Err
	}
	if execCtx != nil && execCtx.Err() != nil {
		return nil, false, execCtx.Err()
	}
	var childEnds, readEnds []*os.File
	closeAll := func(fs []*os.File) {
		for _, f := range fs {
			f.Close()
		}
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return nil, false, err
	}
	childEnds = append(childEnds, stdin)
	files := []*os.File{stdin}
	writers := make([]io.Writer, 0, 2)
	for _, w := range []io.Writer{cmd.Stdout, cmd.Stderr} {
		switch f := w.(type) {
		case nil:
			devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
			if err != nil {
				closeAll(childEnds)
				closeAll(readEnds)

				return nil, false, err
			}
			childEnds = append(childEnds, devNull)
			files = append(files, devNull)
		case *os.File:
			files = append(files, f)
		default:
			pr, pw, err := os.Pipe()
			if err != nil {
				closeAll(childEnds)
				closeAll(readEnds)

				return nil, false, err
			}
			childEnds = append(childEnds, pw)
			readEnds = append(readEnds, pr)
			writers = append(writers, w)
			files = append(files, pw)
		}
	}
	files = append(files, cmd.ExtraFiles...)
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	r, sent, err := s.spawn(spawnRequest{
		Path:   cmd.Path,
		Args:   cmd.Args,
		Env:    dedupEnv(env),
		Setsid: cmd.SysProcAttr != nil && cmd.SysProcAttr.Setsid,
	}, files)
	// The child has its own copies now (or never will).
	closeAll(childEnds)
	if err != nil {
		closeAll(readEnds)

		return nil, sent, err
	}
	// A CLONE_PARENT child is reaped only by our Wait, so its pid stays valid; FindProcess opens a pidfd for it.
	proc, err := os.FindProcess(r.Pid)
	if err != nil {
		closeAll(readEnds)

		return nil, true, fmt.Errorf("find spawned process %d: %w", r.Pid, err)
	}
	sp = &spawnedCmd{proc: proc}
	for i, r := range readEnds {
		sp.copies.Add(1)
		go func(w io.Writer, r *os.File) {
			defer sp.copies.Done()
			_, err := io.Copy(w, r)
			r.Close()
			if err != nil {
				sp.copyMu.Lock()
				if sp.copyErr == nil {
					sp.copyErr = err
				}
				sp.copyMu.Unlock()
			}
		}(writers[i], r)
	}
	if execCtx != nil {
		sp.stopKill = context.AfterFunc(execCtx, func() { _ = proc.Kill() })
	}

	return sp, true, nil
}

// Wait waits for the child and its output, with the errors exec.Cmd.Wait returns.
func (sp *spawnedCmd) Wait() error {
	state, err := sp.proc.Wait()
	if sp.stopKill != nil {
		sp.stopKill()
	}
	sp.copies.Wait()
	sp.state = state
	if err != nil {
		return err
	}
	if !state.Success() {
		return &exec.ExitError{ProcessState: state}
	}
	sp.copyMu.Lock()
	defer sp.copyMu.Unlock()

	return sp.copyErr
}

// dedupEnv keeps the last value of a repeated variable, as exec.Cmd does.
func dedupEnv(env []string) []string {
	idx := make(map[string]int, len(env))
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := idx[k]; ok {
			out[i] = kv

			continue
		}
		idx[k] = len(out)
		out = append(out, kv)
	}

	return out
}

// startCmd starts the Firecracker start chain, through a spawner when one can be reached.
func (p *Process) startCmd(ctx context.Context) error {
	if fcSpawners > 0 {
		s, err := getSpawner()
		if err == nil {
			var sp *spawnedCmd
			var sent bool
			sp, sent, err = startSpawned(s, p.cmd, p.execCtx)
			if err == nil {
				p.spawned = sp

				return nil
			}
			if sent {
				return err
			}
		}
		spawner.warnOnce.Do(func() {
			zap.L().Warn("fc spawner unavailable, starting Firecracker from the orchestrator", zap.Error(err))
		})
		fallback.Note(ctx, "fc.spawner", spawnerFallbackReason(err))
	}

	return p.cmd.Start()
}

func (p *Process) waitCmd() error {
	if p.spawned != nil {
		return p.spawned.Wait()
	}

	return p.cmd.Wait()
}

// osProcess is the started process, or nil before a successful start.
func (p *Process) osProcess() *os.Process {
	if p.spawned != nil {
		return p.spawned.proc
	}

	return p.cmd.Process
}

// processState is the wait status once waitCmd has returned, else nil.
func (p *Process) processState() *os.ProcessState {
	if p.spawned != nil {
		return p.spawned.state
	}

	return p.cmd.ProcessState
}
