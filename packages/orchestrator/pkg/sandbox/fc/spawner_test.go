//go:build linux

package fc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The spawner is this test binary executed again: its init sees
// E2B_FC_SPAWNER_SERVE and serves instead of running the tests.
func testSpawner(t *testing.T) *spawnerClient {
	t.Helper()

	s, err := getSpawner()
	require.NoError(t, err)

	return s
}

func TestSpawnerChildIsOurChild(t *testing.T) {
	s := testSpawner(t)

	var stdout, stderr bytes.Buffer
	cmd := exec.Command("sh", "-c", `echo "$PPID $FOO"; echo oops >&2; exit 3`)
	cmd.Env = []string{"FOO=a", "FOO=b"}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	sp, sent, err := startSpawned(context.Background(), s, cmd, context.Background())
	require.NoError(t, err)
	require.True(t, sent)

	err = sp.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 3, exitErr.ExitCode())
	require.Equal(t, 3, sp.state.ExitCode())
	// CLONE_PARENT: the parent of the child is this process, not the spawner.
	require.Equal(t, fmt.Sprintf("%d b\n", os.Getpid()), stdout.String())
	require.Equal(t, "oops\n", stderr.String())
}

func TestSpawnerPassesExtraFiles(t *testing.T) {
	s := testSpawner(t)

	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()

	cmd := exec.Command("sh", "-c", `echo extra >&3`)
	cmd.ExtraFiles = []*os.File{w}
	sp, _, err := startSpawned(context.Background(), s, cmd, context.Background())
	w.Close()
	require.NoError(t, err)
	require.NoError(t, sp.Wait())

	// EOF only comes when neither the spawner nor the child keeps a copy.
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "extra\n", string(b))
}

func TestSpawnerChildGetsOnlyItsDescriptors(t *testing.T) {
	s := testSpawner(t)

	var stdout bytes.Buffer
	// The trailing ":" keeps the shell from exec'ing ls in place (bash does that for a lone
	// command), which would make $$ ls itself and list ls's own directory descriptor.
	cmd := exec.Command("sh", "-c", `ls /proc/$$/fd; :`)
	cmd.Stdout = &stdout
	sp, _, err := startSpawned(context.Background(), s, cmd, context.Background())
	require.NoError(t, err)
	require.NoError(t, sp.Wait())

	// No control socket and no descriptor of another request.
	require.Equal(t, []string{"0", "1", "2"}, strings.Fields(stdout.String()))
}

func TestSpawnerKillsWhenContextEnds(t *testing.T) {
	s := testSpawner(t)

	ctx, cancel := context.WithCancel(context.Background())
	sp, _, err := startSpawned(context.Background(), s, exec.Command("sleep", "30"), ctx)
	require.NoError(t, err)
	cancel()

	err = sp.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled())
	require.Equal(t, syscall.SIGKILL, status.Signal())
}

func TestSpawnerRefusesMissingBinary(t *testing.T) {
	s := testSpawner(t)

	cmd := &exec.Cmd{Path: "/nonexistent/fc-start-chain", Args: []string{"fc-start-chain"}}
	_, sent, err := startSpawned(context.Background(), s, cmd, context.Background())
	require.Error(t, err)
	require.True(t, sent)
	require.Contains(t, err.Error(), "/nonexistent/fc-start-chain")
}

func TestSpawnerConcurrentStarts(t *testing.T) {
	s := testSpawner(t)

	const n = 64
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()

			var stdout bytes.Buffer
			cmd := exec.Command("sh", "-c", fmt.Sprintf("echo %d", i))
			cmd.Stdout = &stdout
			sp, _, err := startSpawned(context.Background(), s, cmd, context.Background())
			if err == nil {
				err = sp.Wait()
			}
			if err == nil && stdout.String() != fmt.Sprintf("%d\n", i) {
				err = fmt.Errorf("start %d wrote %q", i, stdout.String())
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}

func TestProcessStartCmdThroughSpawner(t *testing.T) {
	old := fcSpawners
	fcSpawners = 1
	t.Cleanup(func() { fcSpawners = old })

	var stdout bytes.Buffer
	cmd := exec.Command("sh", "-c", "echo hi; exit 7")
	cmd.Stdout = &stdout
	p := &Process{cmd: cmd, execCtx: context.Background()}

	require.NoError(t, p.startCmd(context.Background()))
	require.NotNil(t, p.spawned)
	require.Nil(t, p.cmd.Process, "exec.Cmd must not have started it")
	pid := p.osProcess().Pid
	require.Nil(t, p.processState())

	err := p.waitCmd()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 7, p.processState().ExitCode())
	require.Equal(t, pid, p.processState().Pid())
	require.Equal(t, "hi\n", stdout.String())
}

func TestProcessStartCmdWithoutSpawner(t *testing.T) {
	old := fcSpawners
	fcSpawners = 0
	t.Cleanup(func() { fcSpawners = old })

	p := &Process{cmd: exec.Command("true"), execCtx: context.Background()}
	require.NoError(t, p.startCmd(context.Background()))
	require.Nil(t, p.spawned)
	require.Equal(t, p.cmd.Process, p.osProcess())
	require.NoError(t, p.waitCmd())
	require.Equal(t, 0, p.processState().ExitCode())
}

// BenchmarkStartWithManyFiles measures the start (not the run) of a child with
// 2,000 descriptors open in this process (E2B_BENCH_FDS) and 1 to 64 starts at
// a time, the way the orchestrator starts Firecracker chains during a burst of
// resumes.
func BenchmarkStartWithManyFiles(b *testing.B) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(b, err)
	defer devNull.Close()

	var held []*os.File
	defer func() {
		for _, f := range held {
			f.Close()
		}
	}()
	// E2B_BENCH_FDS overrides the number of held descriptors.
	heldFiles := 2000
	if v := os.Getenv("E2B_BENCH_FDS"); v != "" {
		_, err := fmt.Sscan(v, &heldFiles)
		require.NoError(b, err)
	}
	for range heldFiles {
		fd, err := syscall.Dup(int(devNull.Fd()))
		require.NoError(b, err)
		syscall.CloseOnExec(fd)
		held = append(held, os.NewFile(uintptr(fd), "held"))
	}

	s, err := getSpawner()
	require.NoError(b, err)

	for _, workers := range []int{1, 8, 32, 64} {
		for _, mode := range []string{"exec", "spawner"} {
			b.Run(fmt.Sprintf("%s-%d", mode, workers), func(b *testing.B) {
				benchStarts(b, s, mode, workers)
			})
		}
	}
}

func benchStarts(b *testing.B, s *spawnerClient, mode string, workers int) {
	b.Helper()

	var mu sync.Mutex
	var starts []time.Duration
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(b.N) {
				cmd := exec.Command("true")
				cmd.Stdout = io.Discard
				t0 := time.Now()
				var wait func() error
				if mode == "spawner" {
					sp, _, err := startSpawned(context.Background(), s, cmd, context.Background())
					if err != nil {
						b.Error(err)

						return
					}
					wait = sp.Wait
				} else {
					if err := cmd.Start(); err != nil {
						b.Error(err)

						return
					}
					wait = cmd.Wait
				}
				d := time.Since(t0)
				_ = wait()
				mu.Lock()
				starts = append(starts, d)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	slices.Sort(starts)
	var sum time.Duration
	for _, d := range starts {
		sum += d
	}
	b.ReportMetric(float64(sum.Microseconds())/float64(len(starts)), "start-us/op")
	b.ReportMetric(float64(starts[len(starts)*9/10].Microseconds()), "start-p90-us")
}

func TestDedupEnvKeepsLastValue(t *testing.T) {
	require.Equal(t, []string{"A=3", "B=2"}, dedupEnv([]string{"A=1", "B=2", "A=3"}))
}

func TestSpawnerCount(t *testing.T) {
	for v, want := range map[string]int{"": 0, "0": 0, "-1": 0, "off": 0, "1": 1, " 4 ": 4, "99": 16} {
		require.Equal(t, want, spawnerCount(v), "E2B_FC_SPAWNER=%q", v)
	}
}

func TestSpawnerReplyCarriesTimes(t *testing.T) {
	s := testSpawner(t)

	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer devNull.Close()

	before := time.Now().UnixNano()
	r, sent, err := s.spawn(spawnRequest{Path: "/bin/true", Args: []string{"true"}},
		[]*os.File{devNull, devNull, devNull})
	require.NoError(t, err)
	require.True(t, sent)

	proc, err := os.FindProcess(r.Pid)
	require.NoError(t, err)
	_, err = proc.Wait()
	require.NoError(t, err)

	require.LessOrEqual(t, before, r.RecvNS)
	require.LessOrEqual(t, r.RecvNS, r.ForkNS)
	require.LessOrEqual(t, r.ForkNS, r.DoneNS)
}

func TestSpawnPhasesKeepOrder(t *testing.T) {
	// Without a recorder in ctx nothing is recorded; the marks of a reply from
	// a clock slightly behind must not make a phase negative or panic.
	now := time.Now()
	spawnPhases(context.Background(), now, now.Add(time.Millisecond), spawnReply{
		RecvNS: now.Add(-time.Microsecond).UnixNano(), ForkNS: now.UnixNano(), DoneNS: now.Add(500 * time.Microsecond).UnixNano(),
	})
	spawnPhases(context.Background(), now, now, spawnReply{})
}

// A reply that comes after the start gave up waiting reports a child that
// nobody waits for any more: it is killed and reaped, not left running.
func TestSpawnerKillsAChildReportedAfterTheTimeout(t *testing.T) {
	saved := spawnerReplyTimeout
	spawnerReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { spawnerReplyTimeout = saved })

	// A spawner of our own that answers only when the test says so.
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	peer := os.NewFile(uintptr(fds[1]), "fc-spawner-peer")
	defer peer.Close()
	ours := os.NewFile(uintptr(fds[0]), "fc-spawner-ctl")
	c, err := net.FileConn(ours)
	ours.Close()
	require.NoError(t, err)
	s := newSpawnerClient(c.(*net.UnixConn))
	defer s.conn.Close()
	go s.readReplies()

	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer devNull.Close()
	_, sent, err := s.spawn(spawnRequest{Path: "/bin/true", Args: []string{"true"}},
		[]*os.File{devNull, devNull, devNull})
	require.True(t, sent)
	require.EqualError(t, err, "fc spawner did not answer")

	buf := make([]byte, spawnerMaxRequest)
	oob := make([]byte, unix.CmsgSpace(spawnerMaxFiles*4))
	n, oobn, _, _, err := unix.Recvmsg(int(peer.Fd()), buf, oob, unix.MSG_CMSG_CLOEXEC)
	require.NoError(t, err)
	received, err := receivedFiles(oob[:oobn])
	require.NoError(t, err)
	for _, fd := range received {
		unix.Close(fd)
	}
	var req spawnRequest
	require.NoError(t, json.Unmarshal(buf[:n], &req))

	// The late answer reports a child of this process, as a CLONE_PARENT fork
	// of the spawner is.
	sleep, err := exec.LookPath("sleep")
	require.NoError(t, err)
	pid, err := syscall.ForkExec(sleep, []string{"sleep", "60"}, &syscall.ProcAttr{})
	require.NoError(t, err)
	b, err := json.Marshal(spawnReply{ID: req.ID, Pid: pid})
	require.NoError(t, err)
	_, err = unix.Write(int(peer.Fd()), b)
	require.NoError(t, err)

	// kill(pid, 0) still finds a zombie: ESRCH means killed and reaped.
	require.Eventually(t, func() bool { return errors.Is(unix.Kill(pid, 0), unix.ESRCH) },
		10*time.Second, 10*time.Millisecond, "the late child %d is still there", pid)
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Empty(t, s.pending)
	require.Empty(t, s.abandoned)
}

// A reply the spawner wrote before it exited still reaches its start: the
// exit is handled once the socket is read to its end, not before.
func TestSpawnerExitKeepsTheRepliesAlreadySent(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	peer := os.NewFile(uintptr(fds[1]), "fc-spawner-peer")
	ours := os.NewFile(uintptr(fds[0]), "fc-spawner-ctl")
	c, err := net.FileConn(ours)
	ours.Close()
	require.NoError(t, err)
	s := newSpawnerClient(c.(*net.UnixConn))

	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer devNull.Close()
	type result struct {
		r   spawnReply
		err error
	}
	got := make(chan result, 1)
	go func() {
		r, _, err := s.spawn(spawnRequest{Path: "/bin/true", Args: []string{"true"}}, []*os.File{devNull, devNull, devNull})
		got <- result{r, err}
	}()

	// The spawner reads the request, answers it and exits.
	buf := make([]byte, spawnerMaxRequest)
	oob := make([]byte, unix.CmsgSpace(spawnerMaxFiles*4))
	n, oobn, _, _, err := unix.Recvmsg(int(peer.Fd()), buf, oob, unix.MSG_CMSG_CLOEXEC)
	require.NoError(t, err)
	received, err := receivedFiles(oob[:oobn])
	require.NoError(t, err)
	for _, fd := range received {
		unix.Close(fd)
	}
	var req spawnRequest
	require.NoError(t, json.Unmarshal(buf[:n], &req))
	b, err := json.Marshal(spawnReply{ID: req.ID, Pid: 4242})
	require.NoError(t, err)
	_, err = unix.Write(int(peer.Fd()), b)
	require.NoError(t, err)
	require.NoError(t, peer.Close())

	// Its exit is seen before its replies are read.
	exited := make(chan struct{})
	go func() {
		s.spawnerExited(errors.New("exit status 2"))
		close(exited)
	}()
	time.Sleep(20 * time.Millisecond)
	go s.readReplies()

	res := <-got
	require.NoError(t, res.err)
	require.Equal(t, 4242, res.r.Pid)
	<-exited
	_, sent, err := s.spawn(spawnRequest{Path: "/bin/true"}, []*os.File{devNull, devNull, devNull})
	require.ErrorIs(t, err, errSpawnerGone)
	require.False(t, sent, "a later start falls back to a local one")
}

// A spawner killed with SIGKILL, as the OOM killer would: the starts that come
// to it start from the orchestrator until the backoff has passed, then a new
// spawner process takes them again.
//
//nolint:paralleltest // replaces the package's spawners
func TestSpawnerKilledIsStartedAgain(t *testing.T) {
	spawner.mu.Lock()
	savedSlots := spawner.slots
	spawner.slots = nil
	spawner.mu.Unlock()
	savedN, savedBase := fcSpawners, spawnerRestartBase
	fcSpawners, spawnerRestartBase = 1, 200*time.Millisecond
	t.Cleanup(func() {
		spawner.mu.Lock()
		for _, sl := range spawner.slots {
			if sl.client != nil {
				sl.client.kill("test ends")
			}
		}
		spawner.slots = savedSlots
		spawner.mu.Unlock()
		fcSpawners, spawnerRestartBase = savedN, savedBase
	})

	start := func() (*Process, string) {
		var out bytes.Buffer
		cmd := exec.Command("sh", "-c", "echo started")
		cmd.Stdout = &out
		p := &Process{cmd: cmd, execCtx: context.Background()}
		require.NoError(t, p.startCmd(context.Background()))
		_ = p.waitCmd()

		return p, out.String()
	}

	first, err := getSpawner()
	require.NoError(t, err)
	require.NotNil(t, first.proc)
	p, out := start()
	require.NotNil(t, p.spawned, "started through the spawner")
	require.Equal(t, "started\n", out)

	require.NoError(t, first.proc.Kill())
	require.Eventually(t, func() bool { dead, _ := first.deadState(); return dead }, 10*time.Second, 10*time.Millisecond)

	p, out = start()
	require.Nil(t, p.spawned, "within the backoff the start does not wait for a spawner")
	require.Equal(t, "started\n", out)

	var second *spawnerClient
	require.Eventually(t, func() bool {
		second, err = getSpawner()

		return err == nil
	}, 10*time.Second, 50*time.Millisecond)
	require.NotSame(t, first, second)
	require.NotEqual(t, first.proc.Pid, second.proc.Pid)
	p, out = start()
	require.NotNil(t, p.spawned, "a new spawner takes the starts again")
	require.Equal(t, "started\n", out)
	require.Equal(t, int64(1), liveSpawners())
}

// fakeSpawnerClient is a client on a socket pair, with no process behind it.
func fakeSpawnerClient(t *testing.T) *spawnerClient {
	t.Helper()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	peer := os.NewFile(uintptr(fds[1]), "peer")
	ours := os.NewFile(uintptr(fds[0]), "ours")
	c, err := net.FileConn(ours)
	ours.Close()
	require.NoError(t, err)
	s := newSpawnerClient(c.(*net.UnixConn))
	s.started = time.Now()
	t.Cleanup(func() {
		s.conn.Close()
		peer.Close()
	})

	return s
}

// withFakeSpawners runs the pool on clients from start, with a short backoff,
// and puts everything back after the test.
func withFakeSpawners(t *testing.T, places int, start func() (*spawnerClient, error)) {
	t.Helper()

	spawner.mu.Lock()
	savedSlots := spawner.slots
	spawner.slots = nil
	spawner.mu.Unlock()
	savedStart, savedBase, savedN := startSpawnerFunc, spawnerRestartBase, fcSpawners
	startSpawnerFunc, spawnerRestartBase, fcSpawners = start, 100*time.Millisecond, places
	t.Cleanup(func() {
		spawner.mu.Lock()
		spawner.slots = savedSlots
		spawner.mu.Unlock()
		startSpawnerFunc, spawnerRestartBase, fcSpawners = savedStart, savedBase, savedN
	})
}

func TestSpawnerIsStartedAgainAfterABackoff(t *testing.T) {
	starts := 0
	withFakeSpawners(t, 1, func() (*spawnerClient, error) {
		starts++

		return fakeSpawnerClient(t), nil
	})

	first, err := getSpawner()
	require.NoError(t, err)
	again, err := getSpawner()
	require.NoError(t, err)
	require.Same(t, first, again)
	require.Equal(t, 1, starts)
	require.Equal(t, int64(1), liveSpawners())

	first.fail(errors.New("fc spawner exited: signal: killed"))
	_, err = getSpawner()
	require.ErrorIs(t, err, errSpawnerGone, "within the backoff the start falls back")
	require.Equal(t, "gone", spawnerFallbackReason(err))
	require.Equal(t, 1, starts)
	require.Zero(t, liveSpawners())

	time.Sleep(150 * time.Millisecond)
	second, err := getSpawner()
	require.NoError(t, err)
	require.NotSame(t, first, second)
	require.Equal(t, 2, starts)
}

func TestSpawnerStartFailureIsRetriedAfterABackoff(t *testing.T) {
	starts := 0
	withFakeSpawners(t, 1, func() (*spawnerClient, error) {
		starts++
		if starts == 1 {
			return nil, fmt.Errorf("start fc spawner: %w", unix.EAGAIN)
		}

		return fakeSpawnerClient(t), nil
	})

	_, err := getSpawner()
	require.ErrorIs(t, err, unix.EAGAIN)
	_, err = getSpawner()
	require.Error(t, err)
	require.Equal(t, 1, starts, "not started again within the backoff")

	time.Sleep(150 * time.Millisecond)
	_, err = getSpawner()
	require.NoError(t, err, "a failed start is not cached for good")
	require.Equal(t, 2, starts)
}

func TestSpawnerTurnPassesOverAGoneSpawner(t *testing.T) {
	var made []*spawnerClient
	withFakeSpawners(t, 2, func() (*spawnerClient, error) {
		c := fakeSpawnerClient(t)
		made = append(made, c)

		return c, nil
	})

	a, err := getSpawner()
	require.NoError(t, err)
	b, err := getSpawner()
	require.NoError(t, err)
	require.NotSame(t, a, b)

	a.kill("did not take a request")
	for range 6 {
		c, err := getSpawner()
		require.NoError(t, err)
		require.Same(t, b, c, "the gone spawner is passed over")
	}
	require.Len(t, made, 2)
	require.Equal(t, int64(1), liveSpawners())
}

func TestSpawnerFallbackReason(t *testing.T) {
	require.Equal(t, "stuck", spawnerFallbackReason(fmt.Errorf("fc spawner request: %w", os.ErrDeadlineExceeded)))
	require.Equal(t, "request", spawnerFallbackReason(fmt.Errorf("%w: 17 descriptors", errSpawnerRequest)))
	require.Equal(t, "gone", spawnerFallbackReason(errSpawnerGone))
	require.Equal(t, "unavailable", spawnerFallbackReason(errors.New("start fc spawner: fork/exec")))
	require.Equal(t, time.Second, spawnerBackoff(1))
	require.Equal(t, spawnerRestartMax, spawnerBackoff(30))
}
