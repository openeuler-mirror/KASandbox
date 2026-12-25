//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/childlog"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

const (
	// TapQueueOffload is what Firecracker sets for a guest that negotiates GUEST_CSUM, TSO4, TSO6 and UFO.
	TapQueueOffload = unix.TUN_F_CSUM | unix.TUN_F_TSO4 | unix.TUN_F_TSO6 | unix.TUN_F_UFO
	// TapQueueVnetHdrSize is the sizeof(struct virtio_net_hdr_v1) that --tap-keeper sets via TUNSETVNETHDRSZ.
	TapQueueVnetHdrSize = 12
)

// tapHold has the tap keeper hold each slot's TAP queue, outside the orchestrator, whose fd table every fork copies;
// Firecracker gets a copy, so neither its start nor the tun_detach of its exit takes rtnl for the TAP. On with
// E2B_PAUSE_DEFER_VMM_EXIT.
var tapHold = env.SwitchOn("E2B_PAUSE_DEFER_VMM_EXIT")

type tapKeeper struct {
	mu    sync.Mutex
	conn  *os.File
	pidfd int
	alive atomic.Bool
	proc  *os.Process // nil for a keeper made by a test
	// exited is closed once the keeper process has been waited for; nil for a keeper made by a test.
	exited chan struct{}
}

var keeper atomic.Pointer[tapKeeper]

// StartTapKeeper starts the tap keeper under E2B_PAUSE_DEFER_VMM_EXIT, before the network pool fills; a failed start is retried.
func StartTapKeeper(_ context.Context, helper string) {
	if !tapHold || helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return
	}
	keeperRestart.helper.Store(&helper)
	restartKeeper(nil) //nolint:contextcheck // the first start is a restart without a keeper to replace
}

// startTapKeeper starts a tap keeper process; permanent reports a failure that a later start cannot get past.
func startTapKeeper(ctx context.Context, helper string) (_ *tapKeeper, permanent bool, _ error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, false, fmt.Errorf("tap keeper: socketpair: %w", err)
	}
	// The orchestrator's end goes through the poller, so its requests can have a deadline.
	if err := unix.SetNonblock(fds[0], true); err != nil {
		unix.Close(fds[0])
		unix.Close(fds[1])

		return nil, false, fmt.Errorf("tap keeper: nonblock: %w", err)
	}
	parent := os.NewFile(uintptr(fds[0]), "tap-keeper")
	child := os.NewFile(uintptr(fds[1]), "tap-keeper-peer")
	cmd := exec.Command(helper, "--tap-keeper", "-offload", strconv.Itoa(TapQueueOffload))
	cmd.ExtraFiles = []*os.File{child}
	cmd.Env = append(os.Environ(), "GOMAXPROCS=1")
	// Its output goes to our log through a pipe, not to our stdout and stderr (see childlog). The keeper never forks;
	// WaitDelay bounds Wait regardless.
	out := childlog.New("tap-keeper")
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second
	err = cmd.Start()
	child.Close()
	if err != nil {
		parent.Close()

		return nil, false, fmt.Errorf("tap keeper: start: %w", err)
	}
	pidfd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	if err != nil {
		parent.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, true, fmt.Errorf("tap keeper: pidfd_open: %w", err)
	}
	// Probe pidfd_getfd once (Linux 5.6+, ptrace policy or seccomp may refuse it), so a node without it holds no queue.
	probe, err := unix.PidfdGetfd(pidfd, 3, 0)
	if err != nil {
		parent.Close()
		unix.Close(pidfd)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, true, fmt.Errorf("tap keeper: pidfd_getfd unavailable, keeping taps opened by name: %w", err)
	}
	unix.Close(probe)
	k := &tapKeeper{conn: parent, pidfd: pidfd, proc: cmd.Process, exited: make(chan struct{})}
	k.alive.Store(true)
	go func() {
		err := cmd.Wait()
		_ = out.Close()
		k.alive.Store(false)
		close(k.exited)
		keeperExited(k, err)
	}()
	logger.L().Info(ctx, "tap keeper started", zap.Int("pid", cmd.Process.Pid))

	return k, false, nil
}

func (k *tapKeeper) request(msg string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.deadline()
	if _, err := k.conn.Write([]byte(msg)); err != nil {
		return "", k.failed("write", err)
	}
	buf := make([]byte, 512)
	n, err := k.conn.Read(buf)
	if err != nil {
		return "", k.failed("read", err)
	}
	reply := string(buf[:n])
	if !strings.HasPrefix(reply, "OK") {
		return "", errors.New(reply)
	}

	return strings.TrimSpace(strings.TrimPrefix(reply, "OK")), nil
}

// pass sends fds to the keeper, which closes its copies a second later in order: the caller's close is not the last.
func (k *tapKeeper) pass(fds ...int) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	rc, err := k.conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("tap keeper raw conn: %w", err)
	}
	k.deadline()
	var sendErr error
	if err := rc.Write(func(s uintptr) bool {
		sendErr = unix.Sendmsg(int(s), []byte("R"), unix.UnixRights(fds...), nil, 0)

		// A full socket of the non-blocking end: wait until it can be written.
		return !errors.Is(sendErr, unix.EAGAIN)
	}); err != nil {
		return k.failed("write", err)
	}
	if sendErr != nil {
		return fmt.Errorf("tap keeper sendmsg: %w", sendErr)
	}
	buf := make([]byte, 512)
	n, err := k.conn.Read(buf)
	if err != nil {
		return k.failed("read", err)
	}
	if reply := string(buf[:n]); !strings.HasPrefix(reply, "OK") {
		return errors.New(reply)
	}

	return nil
}

// handOffToKeeper closes fds after passing copies to the tap keeper, which never forks, so their release runs there.
func handOffToKeeper(fds ...int) {
	defer func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()
	k := activeKeeper()
	if k == nil {
		return
	}
	if err := k.pass(fds...); err != nil {
		logger.L().Warn(context.Background(), "tap keeper: cannot hand off a socket", zap.Error(err))
	}
}

// activeKeeper returns the running tap keeper, or nil; a keeper that is gone is started again after its backoff.
func activeKeeper() *tapKeeper {
	k := keeper.Load()
	if k == nil || !k.alive.Load() {
		return restartKeeper(k)
	}

	return k
}

// heldTap is owner's descriptor number of the slot's TAP queue; 0, or an owner that is gone, means none.
type heldTap struct {
	mu    sync.Mutex
	fd    int
	owner *tapKeeper
}

func (h *heldTap) heldBy(k *tapKeeper) int {
	if h.fd <= 0 || h.owner != k {
		return 0
	}

	return h.fd
}

// holdTap has the keeper hold a TAP queue for the slot unless one is held; on failure Firecracker opens it by name.
func (s *Slot) holdTap(ctx context.Context) {
	k := activeKeeper()
	if k == nil {
		return
	}
	s.tap.mu.Lock()
	defer s.tap.mu.Unlock()
	if s.tap.heldBy(k) > 0 {
		return
	}
	s.tap.fd, s.tap.owner = 0, nil
	reply, err := k.request(fmt.Sprintf("O %d %s %s", s.Idx, s.NamespacePath(), s.TapName()))
	if err != nil {
		logger.L().Warn(ctx, "tap keeper: cannot hold the tap queue", zap.Int("slot_index", s.Idx), zap.Error(err))

		return
	}
	fd, err := strconv.Atoi(reply)
	if err != nil || fd <= 0 {
		logger.L().Warn(ctx, "tap keeper: bad reply", zap.Int("slot_index", s.Idx), zap.String("reply", reply))

		return
	}
	s.tap.fd, s.tap.owner = fd, k
}

// ReleaseHeldTap has the keeper close the slot's TAP queue, before the slot goes or Firecracker opens the TAP by name.
func (s *Slot) ReleaseHeldTap(ctx context.Context) {
	s.tap.mu.Lock()
	defer s.tap.mu.Unlock()
	if s.tap.fd <= 0 {
		return
	}
	owner := s.tap.owner
	s.tap.fd, s.tap.owner = 0, nil
	k := activeKeeper()
	if k == nil || k != owner {
		return
	}
	if _, err := k.request(fmt.Sprintf("C %d", s.Idx)); err != nil {
		logger.L().Warn(ctx, "tap keeper: cannot release the tap queue", zap.Int("slot_index", s.Idx), zap.Error(err))
	}
}

func (s *Slot) HoldsTapQueue() bool {
	s.tap.mu.Lock()
	defer s.tap.mu.Unlock()
	k := keeper.Load()

	return k != nil && k.alive.Load() && s.tap.heldBy(k) > 0
}

// siocGSkNS is SIOCGSKNS: the namespace a tun file was opened in, answered without RTNL, unlike TUNGETDEVNETNS.
const siocGSkNS = 0x894c

// checkTapQueueNetns returns an error unless the tap queue fd was opened in the network namespace at nsPath. A tun
// driver without SIOCGSKNS answers EFAULT (it reads the missing argument) or EINVAL and leaves nothing to check.
func checkTapQueueNetns(fd int, nsPath string) error {
	// SIOCGSKNS answers for any socket; TUNGETFEATURES, also answered without RTNL, tells a tun queue from the rest.
	if _, err := unix.IoctlGetUint32(fd, unix.TUNGETFEATURES); err != nil {
		return fmt.Errorf("not a tun queue: %w", err)
	}
	nsfd, err := unix.IoctlRetInt(fd, siocGSkNS)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EFAULT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("namespace of the queue: %w", err)
	}
	defer unix.Close(nsfd)
	var got, want unix.Stat_t
	if err := unix.Fstat(nsfd, &got); err != nil {
		return fmt.Errorf("namespace of the queue: %w", err)
	}
	if err := unix.Stat(nsPath, &want); err != nil {
		return fmt.Errorf("namespace of the slot: %w", err)
	}
	if got.Dev != want.Dev || got.Ino != want.Ino {
		return fmt.Errorf("queue is in namespace %d, the slot's %s is %d", got.Ino, nsPath, want.Ino)
	}

	return nil
}

// TakeTapQueue copies the slot's held TAP queue (nil if none) for the Firecracker about to start; the caller closes it
// after the start. Frames left in it are dropped first, so the new sandbox cannot read traffic sent to the previous one.
func (s *Slot) TakeTapQueue() *os.File {
	k := activeKeeper()
	if k == nil {
		return nil
	}
	s.tap.mu.Lock()
	kfd := s.tap.heldBy(k)
	s.tap.mu.Unlock()
	if kfd <= 0 {
		return nil
	}
	// On any failure below the keeper drops its queue, or Firecracker's open of the tap by name fails with EBUSY.
	fail := func(log func(context.Context, string, ...zap.Field), msg, reason string, err error) *os.File {
		log(context.Background(), msg, zap.Int("slot_index", s.Idx), zap.Error(err))
		fallback.Note(context.Background(), "network.tap_hold", reason)
		s.ReleaseHeldTap(context.Background())

		return nil
	}
	fd, err := unix.PidfdGetfd(k.pidfd, kfd, 0)
	if err != nil {
		return fail(logger.L().Warn, "tap keeper: pidfd_getfd failed", "getfd", err)
	}
	// Descriptors match slots by reply order only and every tap is tap0: another slot's queue carries another's traffic.
	if err := checkTapQueueNetns(fd, s.NamespacePath()); err != nil {
		unix.Close(fd)

		return fail(logger.L().Error, "tap keeper: held queue is not the slot's tap", "netns", err)
	}
	// The non-blocking flag is shared with the keeper and Firecracker (one file description); Firecracker sets it too.
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err == nil {
		_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK)
	}
	if err != nil {
		unix.Close(fd)

		return fail(logger.L().Warn, "tap keeper: cannot set the tap queue non-blocking", "flags", err)
	}
	buf := make([]byte, 64*1024)
	for {
		if _, err := unix.Read(fd, buf); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}

			break // EAGAIN: the queue is empty
		}
	}

	return os.NewFile(uintptr(fd), "tap-queue")
}
