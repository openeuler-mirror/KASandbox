//go:build linux

package fc

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
	p := &Process{cmd: cmd, processExt: processExt{execCtx: context.Background()}}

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

	p := &Process{cmd: exec.Command("true"), processExt: processExt{execCtx: context.Background()}}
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
