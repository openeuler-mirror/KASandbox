//go:build linux

package vmm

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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// testSpawner's spawner is this test binary run again, whose init serves on E2B_VMM_SPAWNER_SERVE.
func testSpawner(t *testing.T) *spawnerClient {
	t.Helper()
	s, err := getSpawner()
	require.NoError(t, err)

	return s
}

func TestSpawnerChildGetsOnlyItsDescriptors(t *testing.T) {
	s := testSpawner(t)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	var stdout bytes.Buffer
	// The trailing ":" keeps sh from exec'ing ls in place, which would list ls's own directory descriptor.
	cmd := exec.Command("sh", "-c", `ls /proc/$$/fd; echo extra >&3; :`)
	cmd.Stdout = &stdout
	cmd.ExtraFiles = []*os.File{w}
	sp, _, err := startSpawned(s, cmd, t.Context())
	w.Close()
	require.NoError(t, err)
	require.NoError(t, sp.Wait())
	require.Equal(t, []string{"0", "1", "2", "3"}, strings.Fields(stdout.String()))
	// EOF only comes when neither the spawner nor the child keeps a copy.
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "extra\n", string(b))
}

func TestSpawnerKillsWhenContextEnds(t *testing.T) {
	s := testSpawner(t)
	ctx, cancel := context.WithCancel(context.Background())
	sp, _, err := startSpawned(s, exec.Command("sleep", "30"), ctx)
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
	_, sent, err := startSpawned(s, cmd, context.Background())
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
		wg.Go(func() {
			var stdout bytes.Buffer
			cmd := exec.Command("sh", "-c", fmt.Sprintf("echo %d", i))
			cmd.Stdout = &stdout
			sp, _, err := startSpawned(s, cmd, context.Background())
			if err == nil {
				err = sp.Wait()
			}
			if err == nil && stdout.String() != fmt.Sprintf("%d\n", i) {
				err = fmt.Errorf("start %d wrote %q", i, stdout.String())
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestStartCmdThroughSpawner(t *testing.T) {
	old := vmmSpawners
	vmmSpawners = 1
	t.Cleanup(func() { vmmSpawners = old })
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("sh", "-c", `echo "$PPID $FOO"; echo oops >&2; exit 3`)
	cmd.Env = []string{"FOO=a", "FOO=b"}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	sp, err := StartCmd(t.Context(), t.Context(), cmd)
	require.NoError(t, err)
	require.NotNil(t, sp)
	require.Nil(t, cmd.Process, "exec.Cmd must not have started it")
	pid := OSProcess(cmd, sp).Pid
	require.Nil(t, ProcessStateOf(cmd, sp))
	var exitErr *exec.ExitError
	require.ErrorAs(t, WaitCmd(cmd, sp), &exitErr)
	require.Equal(t, 3, ProcessStateOf(cmd, sp).ExitCode())
	require.Equal(t, pid, ProcessStateOf(cmd, sp).Pid())
	// The child is this process's (CLONE_PARENT), and a repeated variable keeps its last value.
	require.Equal(t, fmt.Sprintf("%d b\n", os.Getpid()), stdout.String())
	require.Equal(t, "oops\n", stderr.String())
}

// answerSpawn reads the next request at the spawner's end peer and answers it with pid.
func answerSpawn(t *testing.T, peer *os.File, pid int) {
	t.Helper()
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
	b, err := json.Marshal(spawnReply{ID: req.ID, Pid: pid})
	require.NoError(t, err)
	_, err = unix.Write(int(peer.Fd()), b)
	require.NoError(t, err)
}

func TestSpawnerKillsAChildReportedAfterTheTimeout(t *testing.T) {
	saved := spawnerReplyTimeout
	spawnerReplyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { spawnerReplyTimeout = saved })
	s, peer := fakeSpawnerClient(t)
	go s.readReplies()
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer devNull.Close()
	_, sent, err := s.spawn(spawnRequest{Path: "/bin/true", Args: []string{"true"}},
		[]*os.File{devNull, devNull, devNull})
	require.True(t, sent)
	require.EqualError(t, err, "vmm spawner did not answer")
	// The late answer reports a child of this process, as a CLONE_PARENT fork does.
	sleep, err := exec.LookPath("sleep")
	require.NoError(t, err)
	pid, err := syscall.ForkExec(sleep, []string{"sleep", "60"}, &syscall.ProcAttr{})
	require.NoError(t, err)
	answerSpawn(t, peer, pid)
	// kill(pid, 0) still finds a zombie: ESRCH means killed and reaped.
	require.Eventually(t, func() bool { return errors.Is(unix.Kill(pid, 0), unix.ESRCH) },
		10*time.Second, 10*time.Millisecond, "the late child %d is still there", pid)
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Empty(t, s.pending)
	require.Empty(t, s.abandoned)
}

func TestSpawnerExitKeepsTheRepliesAlreadySent(t *testing.T) {
	s, peer := fakeSpawnerClient(t)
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
	// The spawner answers the request and exits; its exit is seen before its replies are read.
	answerSpawn(t, peer, 4242)
	require.NoError(t, peer.Close())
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

//nolint:paralleltest // replaces the package's spawners
func TestSpawnerKilledIsStartedAgain(t *testing.T) {
	withSpawners(t, 1, startSpawner)
	t.Cleanup(func() {
		spawner.mu.Lock()
		defer spawner.mu.Unlock()
		for _, sl := range spawner.slots {
			if sl.client != nil {
				sl.client.kill("test ends")
			}
		}
	})
	start := func() (*SpawnedCmd, string) {
		var out bytes.Buffer
		cmd := exec.Command("sh", "-c", "echo started")
		cmd.Stdout = &out
		sp, err := StartCmd(t.Context(), t.Context(), cmd)
		require.NoError(t, err)
		_ = WaitCmd(cmd, sp)

		return sp, out.String()
	}
	first, err := getSpawner()
	require.NoError(t, err)
	require.NotNil(t, first.proc)
	sp, out := start()
	require.NotNil(t, sp, "started through the spawner")
	require.Equal(t, "started\n", out)
	require.NoError(t, first.proc.Kill())
	require.Eventually(t, func() bool { dead, _ := first.deadState(); return dead }, 10*time.Second, 10*time.Millisecond)
	require.Zero(t, liveSpawners())
	sp, out = start()
	require.Nil(t, sp, "within the backoff the start does not wait for a spawner")
	require.Equal(t, "started\n", out)
	var second *spawnerClient
	require.Eventually(t, func() bool {
		second, err = getSpawner()

		return err == nil
	}, 10*time.Second, 50*time.Millisecond)
	require.NotSame(t, first, second)
	require.NotEqual(t, first.proc.Pid, second.proc.Pid)
	sp, out = start()
	require.NotNil(t, sp, "a new spawner takes the starts again")
	require.Equal(t, "started\n", out)
	require.Equal(t, int64(1), liveSpawners())
}

// fakeSpawnerClient returns a client and the spawner's end of its connection, for a spawner the test plays.
func fakeSpawnerClient(t *testing.T) (*spawnerClient, *os.File) {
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

	return s, peer
}

// withSpawners makes getSpawner keep places spawners, started by start, with a 100 ms backoff.
func withSpawners(t *testing.T, places int, start func() (*spawnerClient, error)) {
	t.Helper()
	spawner.mu.Lock()
	savedSlots := spawner.slots
	spawner.slots = nil
	spawner.mu.Unlock()
	savedStart, savedBase, savedN := startSpawnerFunc, spawnerRestartBase, vmmSpawners
	startSpawnerFunc, spawnerRestartBase, vmmSpawners = start, 100*time.Millisecond, places
	t.Cleanup(func() {
		spawner.mu.Lock()
		spawner.slots = savedSlots
		spawner.mu.Unlock()
		startSpawnerFunc, spawnerRestartBase, vmmSpawners = savedStart, savedBase, savedN
	})
}

func TestSpawnerStartFailureIsRetriedAfterABackoff(t *testing.T) {
	starts := 0
	withSpawners(t, 1, func() (*spawnerClient, error) {
		starts++
		if starts == 1 {
			return nil, fmt.Errorf("start vmm spawner: %w", unix.EAGAIN)
		}
		c, _ := fakeSpawnerClient(t)

		return c, nil
	})
	_, err := getSpawner()
	require.ErrorIs(t, err, unix.EAGAIN)
	_, err = getSpawner()
	require.ErrorIs(t, err, errSpawnerGone)
	require.Equal(t, "gone", spawnerFallbackReason(err))
	require.Equal(t, 1, starts, "not started again within the backoff")
	time.Sleep(150 * time.Millisecond)
	_, err = getSpawner()
	require.NoError(t, err, "a failed start is not cached for good")
	require.Equal(t, 2, starts)
}

func TestSpawnerTurnPassesOverAGoneSpawner(t *testing.T) {
	var made []*spawnerClient
	withSpawners(t, 2, func() (*spawnerClient, error) {
		c, _ := fakeSpawnerClient(t)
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

// childGroupAndSession starts sh with attr through StartCmd and returns the pid, process group and session it reports
// from its own /proc/<pid>/stat.
func childGroupAndSession(t *testing.T, attr *syscall.SysProcAttr) (pid, pgrp, sid int) {
	t.Helper()
	var stdout bytes.Buffer
	cmd := exec.Command("sh", "-c", `read -r _ _ _ _ pgrp sid _ < /proc/$$/stat; echo "$$ $pgrp $sid"`)
	cmd.Stdout = &stdout
	cmd.SysProcAttr = attr
	sp, err := StartCmd(t.Context(), t.Context(), cmd)
	require.NoError(t, err)
	require.NoError(t, WaitCmd(cmd, sp))
	_, err = fmt.Sscan(stdout.String(), &pid, &pgrp, &sid)
	require.NoError(t, err, "child wrote %q", stdout.String())

	return pid, pgrp, sid
}

func TestFirecrackerGroupAndSessionOnBothStartPaths(t *testing.T) {
	old := vmmSpawners
	t.Cleanup(func() { vmmSpawners = old })
	ourSid, err := unix.Getsid(0)
	require.NoError(t, err)
	for _, spawners := range []int{0, 1} {
		vmmSpawners = spawners
		pid, pgrp, sid := childGroupAndSession(t, &syscall.SysProcAttr{Setpgid: true})
		require.Equal(t, pid, pgrp, "spawners %d: Setpgid makes the child lead a group of its own", spawners)
		require.Equal(t, ourSid, sid, "spawners %d: Setpgid keeps the starter's session", spawners)
		pid, pgrp, sid = childGroupAndSession(t, &syscall.SysProcAttr{Setsid: true})
		require.Equal(t, pid, pgrp, "spawners %d: Setsid makes the child lead a group of its own", spawners)
		require.Equal(t, pid, sid, "spawners %d: Setsid makes the child lead a session of its own", spawners)
	}
}

//nolint:paralleltest // replaces the package's spawners
func TestStartIntoCgroupBypassesTheSpawners(t *testing.T) {
	withSpawners(t, 1, func() (*spawnerClient, error) {
		t.Error("a spawner was started for a child that has to join a cgroup")

		return nil, errSpawnerGone
	})
	notCgroup, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer notCgroup.Close()
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(notCgroup.Fd())}
	sp, err := StartCmd(t.Context(), t.Context(), cmd)
	// The descriptor reached clone3, which refuses a directory that is not a cgroup.
	require.Error(t, err)
	require.Nil(t, sp)
}

func TestSpawnerCount(t *testing.T) {
	t.Parallel()
	for cpus, want := range map[int]int{1: 1, 8: 1, 64: 2, 96: 3, 128: 4, 384: 4} {
		require.Equal(t, want, spawnerCount(cpus), "%d CPUs", cpus)
	}
}
