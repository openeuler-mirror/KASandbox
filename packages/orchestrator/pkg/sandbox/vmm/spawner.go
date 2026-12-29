//go:build linux

package vmm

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

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/childlog"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

// vmmSpawners (E2B_VMM_SPAWNER) spawners fork VMM processes with CLONE_PARENT, as a fork of the orchestrator copies its fd table.
var vmmSpawners = spawnerCount(env.SwitchValue("E2B_VMM_SPAWNER"))

func spawnerCount(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return 0
	}

	return min(n, 16)
}

const (
	spawnerServeEnv = "E2B_VMM_SPAWNER_SERVE"
	spawnerCtlFD    = 3
	// spawnerMaxRequest bounds one request; the environment is most of it.
	spawnerMaxRequest = 1 << 20
	spawnerMaxFiles   = 16
)

var spawnerReplyTimeout = 30 * time.Second

var errSpawnerGone = errors.New("vmm spawner is not running")

type spawnRequest struct {
	ID     uint64   `json:"id"`
	Path   string   `json:"path"`
	Args   []string `json:"args"`
	Env    []string `json:"env"`
	Setsid bool     `json:"setsid"`
	// Setpgid puts the child in a process group of its own (see SysProcAttr).
	Setpgid bool `json:"setpgid"`
	Files   int  `json:"files"`
}

type spawnReply struct {
	ID  uint64 `json:"id"`
	Pid int    `json:"pid"`
	Err string `json:"err,omitempty"`
}

// IsSpawnerProcess reports whether the current process is running as a VMM spawner helper.
func IsSpawnerProcess() bool {
	return os.Getenv(spawnerServeEnv) == "1"
}

func init() {
	if !IsSpawnerProcess() {
		return
	}
	os.Exit(serveSpawner(os.NewFile(spawnerCtlFD, "vmm-spawner-ctl")))
}

func serveSpawner(ctl *os.File) int {
	// FileConn works on a close-on-exec copy; closing ctl keeps the inheritable fd 3 out of every child.
	c, err := net.FileConn(ctl)
	ctl.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "vmm-spawner: control socket: %v\n", err)

		return 2
	}
	conn, ok := c.(*net.UnixConn)
	if !ok {
		fmt.Fprintf(os.Stderr, "vmm-spawner: control socket is %T\n", c)

		return 2
	}
	var wmu sync.Mutex
	buf := make([]byte, spawnerMaxRequest)
	oob := make([]byte, unix.CmsgSpace(spawnerMaxFiles*4))
	for {
		// ReadMsgUnix sets MSG_CMSG_CLOEXEC, so a received descriptor never leaks into a child forked meanwhile.
		n, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob)
		if err != nil {
			fmt.Fprintf(os.Stderr, "vmm-spawner: read: %v\n", err)

			return 1
		}
		if n == 0 && oobn == 0 {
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
				fmt.Fprintf(os.Stderr, "vmm-spawner: reply %d: %v\n", req.ID, werr)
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

func spawnChild(req spawnRequest, files []int) (int, error) {
	if len(files) != req.Files || len(files) < 3 {
		return 0, fmt.Errorf("request for %d descriptors, received %d", req.Files, len(files))
	}
	// ForkExec reaps a child whose exec failed, but not a CLONE_PARENT one, so a path that cannot run is refused first.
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
			Setpgid:    req.Setpgid,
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
	readDone  chan struct{}

	nextID  atomic.Uint64
	proc    *os.Process
	started time.Time
	// exited is closed once the spawner process has been waited for; nil for a client made by a test.
	exited chan struct{}
}

var spawner struct {
	mu       sync.Mutex
	slots    []spawnerSlot
	next     atomic.Uint64
	warnOnce sync.Once
	// closed is set by CloseSpawners: no spawner is started after it, starts go through the orchestrator.
	closed bool
}

// spawnerSendTimeout: a spawner that takes no request for that long is killed, and the start falls back to a local one.
const spawnerSendTimeout = 5 * time.Second

// A gone or failed spawner starts again after spawnerBackoff(fails); its fails clear once it ran for spawnerStableAfter.
var (
	spawnerRestartBase = time.Second
	spawnerRestartMax  = time.Minute
	spawnerStableAfter = time.Minute
	startSpawnerFunc   = startSpawner
)

var errSpawnerRequest = errors.New("vmm spawner: request too large")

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
	n := max(vmmSpawners, 1)
	spawner.mu.Lock()
	defer spawner.mu.Unlock()
	if spawner.closed {
		return nil, errSpawnerGone
	}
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
			zap.L().Warn("vmm spawner gone, starting it again after a backoff",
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
			zap.L().Warn("start vmm spawner", zap.Int("place", place), zap.Duration("retry_in", spawnerBackoff(sl.fails)), zap.Error(err))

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
	zap.L().Warn("killing a stuck vmm spawner", zap.String("reason", reason))
	s.fail(fmt.Errorf("vmm spawner %s", reason))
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

// SpawnerStatus reports the configured spawner count and currently live spawners.
func SpawnerStatus() (configured int, live int64) {
	return vmmSpawners, liveSpawners()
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
		return nil, fmt.Errorf("vmm spawner socket pair: %w", err)
	}
	ours := os.NewFile(uintptr(fds[0]), "vmm-spawner-ctl")
	theirs := os.NewFile(uintptr(fds[1]), "vmm-spawner-ctl-child")
	defer theirs.Close()
	cmd := exec.Command("/proc/self/exe")
	cmd.Args = []string{"vmm-spawner"}
	// A few Ps suffice, as a fork waits in the kernel without its P; an empty GODEBUG keeps gctrace out of the log.
	cmd.Env = append(os.Environ(), spawnerServeEnv+"=1", "GOMAXPROCS=8", "GODEBUG=")
	cmd.ExtraFiles = []*os.File{theirs}
	// Its output goes to our log through a pipe, not to our stdout and stderr (see childlog); a VMM it forks
	// gets its own descriptors 0-2, so the pipe closes when the spawner exits. WaitDelay bounds Wait regardless.
	out := childlog.New("vmm-spawner")
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		ours.Close()

		return nil, fmt.Errorf("start vmm spawner: %w", err)
	}
	c, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = out.Close()

		return nil, fmt.Errorf("vmm spawner control socket: %w", err)
	}
	s := newSpawnerClient(c.(*net.UnixConn))
	s.proc, s.started, s.exited = cmd.Process, time.Now(), make(chan struct{})
	go s.readReplies()
	go func() {
		err := cmd.Wait()
		_ = out.Close()
		close(s.exited)
		s.spawnerExited(err)
	}()

	return s, nil
}

// spawnerCloseTimeout bounds how long CloseSpawners waits for the spawners to exit before it kills them.
var spawnerCloseTimeout = 2 * time.Second

// CloseSpawners stops the spawners at shutdown: their control sockets are closed, which ends them, and they are
// waited for, at most spawnerCloseTimeout, then killed. No helper is left to outlive the orchestrator; starts made
// later go through the orchestrator itself.
func CloseSpawners(ctx context.Context) error {
	spawner.mu.Lock()
	spawner.closed = true
	var clients []*spawnerClient
	for i := range spawner.slots {
		if c := spawner.slots[i].client; c != nil {
			clients = append(clients, c)
		}
		spawner.slots[i].client = nil
	}
	spawner.mu.Unlock()
	for _, c := range clients {
		c.fail(errSpawnerGone)
		c.conn.Close()
	}

	return waitSpawnersExit(ctx, clients)
}

// waitSpawnersExit waits for the clients' spawner processes until spawnerCloseTimeout, then kills those left and
// waits for them a little longer.
func waitSpawnersExit(ctx context.Context, clients []*spawnerClient) error {
	deadline := time.NewTimer(spawnerCloseTimeout)
	defer deadline.Stop()
	var killed int
	expired := false
	for _, c := range clients {
		if c.exited == nil {
			continue
		}
		if !expired {
			select {
			case <-c.exited:
				continue
			case <-deadline.C:
				expired = true
			case <-ctx.Done():
				expired = true
			}
		}
		// Past the deadline (or cancelled): kill each one still running.
		select {
		case <-c.exited:
			continue
		default:
		}
		killed++
		if c.proc != nil {
			_ = c.proc.Kill()
		}
		select {
		case <-c.exited:
		case <-time.After(time.Second):
		}
	}
	if killed > 0 {
		logger.L().Warn(ctx, "vmm spawners still ran at shutdown, killed them", zap.Int("killed", killed))

		return fmt.Errorf("%d vmm spawners did not exit within %s", killed, spawnerCloseTimeout)
	}

	return nil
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

// spawnerExited fails the client of an exited spawner once readReplies took the replies left, whose children run.
func (s *spawnerClient) spawnerExited(err error) {
	spawner.mu.Lock()
	closing := spawner.closed
	spawner.mu.Unlock()
	if !closing {
		zap.L().Warn("vmm spawner exited", zap.Error(err))
	}
	select {
	case <-s.readDone:
	case <-time.After(spawnerDrainTimeout):
	}
	s.fail(fmt.Errorf("vmm spawner exited: %v", err))
	s.conn.Close()
}

func (s *spawnerClient) readReplies() {
	defer close(s.readDone)
	buf := make([]byte, 64<<10)
	for {
		n, _, _, _, err := s.conn.ReadMsgUnix(buf, nil)
		if err != nil || n == 0 {
			s.fail(fmt.Errorf("vmm spawner connection closed: %v", err))

			return
		}
		var r spawnReply
		if err := json.Unmarshal(buf[:n], &r); err != nil {
			zap.L().Warn("bad reply from vmm spawner", zap.Error(err))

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

// reapLateChild kills the child of a reply that came after its start gave up: nothing else would kill or reap it.
func reapLateChild(r spawnReply) {
	if r.Err != "" || r.Pid <= 0 {
		return
	}
	zap.L().Warn("vmm spawner answered after the start gave up, killing the child",
		zap.Uint64("request", r.ID), zap.Int("pid", r.Pid))
	// Not reaped yet, so the pid is still this child's; FindProcess opens a pidfd for it.
	proc, err := os.FindProcess(r.Pid)
	if err != nil {
		zap.L().Warn("find late vmm spawner child", zap.Int("pid", r.Pid), zap.Error(err))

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

// spawn asks the spawner to start req; once sent, a failure must not fall back to a local start, which may start twice.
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

		return r, false, fmt.Errorf("vmm spawner request: %w", err)
	}
	timeout := time.NewTimer(spawnerReplyTimeout)
	defer timeout.Stop()
	select {
	case r = <-ch:
	case <-timeout.C:
		s.mu.Lock()
		if _, waiting := s.pending[req.ID]; waiting {
			delete(s.pending, req.ID)
			s.abandoned[req.ID] = struct{}{}
			s.mu.Unlock()

			return r, true, errors.New("vmm spawner did not answer")
		}
		s.mu.Unlock()
		// readReplies took the reply off pending as the timer fired; it is on its way into ch, so take its child.
		r = <-ch
	}
	if r.Err != "" {
		return r, true, fmt.Errorf("vmm spawner: %s", r.Err)
	}

	return r, true, nil
}

// SpawnedCmd represents a child process started via a VMM spawner process.
type SpawnedCmd struct {
	proc  *os.Process
	state *os.ProcessState

	copies  sync.WaitGroup
	copyMu  sync.Mutex
	copyErr error

	stopKill func() bool
}

// startSpawned starts cmd through s as cmd.Start would; with sent false, cmd.Start can still start it.
func startSpawned(s *spawnerClient, cmd *exec.Cmd, execCtx context.Context) (sp *SpawnedCmd, sent bool, err error) {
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
		if w == nil {
			w = io.Discard
		}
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
	files = append(files, cmd.ExtraFiles...)
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	r, sent, err := s.spawn(spawnRequest{
		Path:    cmd.Path,
		Args:    cmd.Args,
		Env:     dedupEnv(env),
		Setsid:  cmd.SysProcAttr != nil && cmd.SysProcAttr.Setsid,
		Setpgid: cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid,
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
	sp = &SpawnedCmd{proc: proc}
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
func (sp *SpawnedCmd) Wait() error {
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

// StartCmd starts cmd through the shared spawner pool when configured,
// falling back to cmd.Start if the spawner is unavailable before the request is sent.
func StartCmd(ctx, execCtx context.Context, cmd *exec.Cmd) (*SpawnedCmd, error) {
	// A spawner cannot put the child in a cgroup: the kernel refuses CLONE_INTO_CGROUP together with CLONE_PARENT.
	intoCgroup := cmd.SysProcAttr != nil && cmd.SysProcAttr.UseCgroupFD
	if vmmSpawners > 0 && !intoCgroup {
		s, err := getSpawner()
		if err == nil {
			var sp *SpawnedCmd
			var sent bool
			sp, sent, err = startSpawned(s, cmd, execCtx)
			if err == nil {
				return sp, nil
			}
			if sent {
				return nil, err
			}
		}
		spawner.warnOnce.Do(func() {
			zap.L().Warn("vmm spawner unavailable, starting VMM from the orchestrator", zap.Error(err))
		})
		fallback.Note(ctx, "vmm.spawner", spawnerFallbackReason(err))
	}

	return nil, cmd.Start()
}

// WaitCmd waits for cmd (or its spawned handle) to exit.
func WaitCmd(cmd *exec.Cmd, sp *SpawnedCmd) error {
	if sp != nil {
		return sp.Wait()
	}

	return cmd.Wait()
}

// OSProcess returns the running os.Process for cmd or its spawned handle.
func OSProcess(cmd *exec.Cmd, sp *SpawnedCmd) *os.Process {
	if sp != nil {
		return sp.proc
	}
	if cmd != nil {
		return cmd.Process
	}

	return nil
}

// ProcessStateOf returns the final os.ProcessState for cmd or its spawned handle.
func ProcessStateOf(cmd *exec.Cmd, sp *SpawnedCmd) *os.ProcessState {
	if sp != nil {
		return sp.state
	}
	if cmd != nil {
		return cmd.ProcessState
	}

	return nil
}
