//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_TAP_HOLD=1 has a long-running tap keeper (fc-netns-exec --tap-keeper)
// hold the TAP queue of each network slot, outside the orchestrator's fd table.
//
// Firecracker opens the TAP by name by default (TUNSETIFF and other ioctls take
// the global rtnl lock). When it exits, the kernel closes its TAP file, and
// tun_detach waits for an RCU expedited grace period inside the rtnl lock and
// takes the link down; the link watch thread later takes rtnl again to handle
// the link down. When a hundred sandboxes pause at once, these exits can only
// complete one by one. With the queues held by the keeper:
//   - at start the orchestrator copies the queue from the keeper with
//     pidfd_getfd and hands it through the start chain to Firecracker as fd 4
//     (FC_TAP_FD), so a snapshot restore no longer takes rtnl for the TAP;
//   - a Firecracker exit only drops its own reference, the queue is not
//     detached and the link does not go down;
//   - the next Firecracker on this slot duplicates the same queue.
//
// The keeper serializes requests over one connection only when slots are
// created for the pool, recycled and destroyed; the copies on the start path
// are independent of each other. The queues live in the keeper rather than in
// the orchestrator because the orchestrator forks for every Firecracker start,
// and the larger the fd table, the more each fork pays to copy it entry by
// entry under a spinlock.
const (
	// TapQueueOffload is the offload Firecracker sets when the guest negotiates
	// GUEST_CSUM, GUEST_TSO4, GUEST_TSO6 and GUEST_UFO; when the negotiation
	// ends differently, Firecracker still sets its own.
	TapQueueOffload = unix.TUN_F_CSUM | unix.TUN_F_TSO4 | unix.TUN_F_TSO6 | unix.TUN_F_UFO
)

var tapHold = os.Getenv("E2B_TAP_HOLD") == "1"

type tapKeeper struct {
	mu    sync.Mutex
	conn  *os.File
	pidfd int
	alive atomic.Bool
	proc  *os.Process // nil for a keeper made by a test
}

var keeper atomic.Pointer[tapKeeper]

// StartTapKeeper starts the tap keeper. Without E2B_TAP_HOLD, or when the start
// fails, it does nothing and Firecracker keeps opening the slots' TAPs by name;
// a keeper that failed to start or is gone is started again later
// (tap_keeper_restart_ext.go). Call it before the network pool starts filling.
func StartTapKeeper(ctx context.Context, helper string) {
	if !tapHold || helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return
	}
	keeperRestart.helper.Store(&helper)
	k, permanent, err := startTapKeeper(ctx, helper)
	if err != nil {
		keeperStartFailed(ctx, permanent, err)

		return
	}
	keeper.Store(k)
}

// startTapKeeper starts a tap keeper process; permanent reports a failure that
// a later start cannot get past.
func startTapKeeper(ctx context.Context, helper string) (_ *tapKeeper, permanent bool, _ error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, false, fmt.Errorf("tap keeper: socketpair: %w", err)
	}
	// The orchestrator's end goes through the poller, so its requests can
	// have a deadline (keeperRequestTimeout).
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
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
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

	// Handing queues to Firecracker relies on pidfd_getfd, which needs Linux
	// 5.6 and can be refused by ptrace policy or seccomp. Probe it once on the
	// keeper's own socket so a node without it never holds a queue at all.
	probe, err := unix.PidfdGetfd(pidfd, 3, 0)
	if err != nil {
		parent.Close()
		unix.Close(pidfd)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		return nil, true, fmt.Errorf("tap keeper: pidfd_getfd unavailable, keeping taps opened by name: %w", err)
	}
	unix.Close(probe)

	k := &tapKeeper{conn: parent, pidfd: pidfd, proc: cmd.Process}
	k.alive.Store(true)
	go func() {
		err := cmd.Wait()
		k.alive.Store(false)
		keeperExited(k, err) // tap_keeper_restart_ext.go
	}()
	logger.L().Info(ctx, "tap keeper started", zap.Int("pid", cmd.Process.Pid))

	return k, false, nil
}

func (k *tapKeeper) request(msg string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	k.deadline() // tap_keeper_restart_ext.go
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

// pass sends fds to the keeper with an "R" request; the keeper closes its
// copies a second later, in order. On success the caller's close of a fd is no
// longer the last.
func (k *tapKeeper) pass(fds ...int) error {
	k.mu.Lock()
	defer k.mu.Unlock()

	rc, err := k.conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("tap keeper raw conn: %w", err)
	}
	k.deadline() // tap_keeper_restart_ext.go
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

// handOffToKeeper closes fds after passing copies to the tap keeper in one
// message, so the socket is finally released in the keeper, which never forks,
// instead of in whichever process drops the last copy. The keeper closes its
// copies in the order given: a pipe write end passed after a socket is closed
// only once the close of the socket has returned (E2B_FW_CLOSE_GATE). Without
// a keeper fds are just closed.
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

// activeKeeper returns the tap keeper if it is still running, nil otherwise;
// a keeper that is gone is started again once its backoff has passed.
func activeKeeper() *tapKeeper {
	k := keeper.Load()
	if k == nil || !k.alive.Load() {
		return restartKeeper(k) // tap_keeper_restart_ext.go
	}

	return k
}

// heldTap is the descriptor number, in the keeper owner, of the TAP queue it
// holds for a slot; 0 means none. A queue held by a keeper that is gone is
// none: its number means nothing in a keeper started again.
type heldTap struct {
	mu    sync.Mutex
	fd    int
	owner *tapKeeper
}

// heldBy returns the descriptor number of the queue k holds for the slot, 0
// when k holds none. s.tap.mu is held.
func (h *heldTap) heldBy(k *tapKeeper) int {
	if h.fd <= 0 || h.owner != k {
		return 0
	}

	return h.fd
}

// holdTap has the keeper open and hold a TAP queue for the slot, and does
// nothing when one is already held. A failure only means that Firecracker keeps
// opening this slot's TAP by name.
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

	reply, err := k.request(fmt.Sprintf("O %d %s %s", s.Idx, filepath.Join(NetNamespacesDir, s.NamespaceID()), s.TapName()))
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

// ReleaseHeldTap has the keeper close the TAP queue held for the slot. Call it
// before the slot is destroyed and before a start in which Firecracker opens
// the TAP by name (template builds).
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

// HoldsTapQueue reports whether the keeper holds a TAP queue for the slot.
func (s *Slot) HoldsTapQueue() bool {
	s.tap.mu.Lock()
	defer s.tap.mu.Unlock()

	k := keeper.Load()

	return k != nil && k.alive.Load() && s.tap.heldBy(k) > 0
}

// siocGSkNS is SIOCGSKNS: on a tun file it opens the network namespace the
// file was opened in. The keeper opens each slot's queue from inside the
// slot's namespace, so that is the slot's. Unlike TUNGETDEVNETNS, the tun
// driver answers it without taking the RTNL lock, which every start would
// otherwise queue on.
const siocGSkNS = 0x894c

// checkTapQueueNetns returns an error unless the tap queue fd was opened in
// the network namespace at nsPath. A tun driver that does not know SIOCGSKNS
// answers EFAULT, as it reads the missing argument, or EINVAL, and leaves
// nothing to check.
func checkTapQueueNetns(fd int, nsPath string) error {
	// SIOCGSKNS answers for any socket; TUNGETFEATURES, also answered
	// without the RTNL lock, tells a tun queue from, say, a netlink socket.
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

// TakeTapQueue copies the TAP queue held for the slot from the keeper for the
// Firecracker about to start: the caller passes the returned file to the child
// and closes it after the start. It returns nil when no queue is held. It first
// drops the frames left in the queue, so the new sandbox cannot read traffic
// sent to the previous one.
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

	// On every failure below the keeper must drop its queue: Firecracker then
	// opens this single queue tap by name, which fails with EBUSY while the
	// keeper still has it attached.
	fd, err := unix.PidfdGetfd(k.pidfd, kfd, 0)
	if err != nil {
		logger.L().Warn(context.Background(), "tap keeper: pidfd_getfd failed", zap.Int("slot_index", s.Idx), zap.Error(err))
		fallback.Note(context.Background(), "network.tap_hold", "getfd")
		s.ReleaseHeldTap(context.Background())

		return nil
	}

	// Keeper descriptors are matched to slots only by the order of its
	// replies. Make sure this is the slot's own tap before a guest gets it:
	// another slot's queue would carry another sandbox's traffic. Every
	// slot's tap is named tap0, so only its network namespace tells them apart.
	if err := checkTapQueueNetns(fd, filepath.Join(NetNamespacesDir, s.NamespaceID())); err != nil {
		unix.Close(fd)
		logger.L().Error(context.Background(), "tap keeper: held queue is not the slot's tap",
			zap.Int("slot_index", s.Idx), zap.Error(err))
		fallback.Note(context.Background(), "network.tap_hold", "netns")
		s.ReleaseHeldTap(context.Background())

		return nil
	}

	// The queue's open file description is shared between the keeper, the
	// orchestrator and Firecracker, and so is its non-blocking flag: set it
	// here to drain the leftover frames; once handed over, Firecracker sets it
	// again itself as usual.
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err == nil {
		_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK)
	}
	if err != nil {
		unix.Close(fd)
		logger.L().Warn(context.Background(), "tap keeper: cannot set the tap queue non-blocking", zap.Int("slot_index", s.Idx), zap.Error(err))
		fallback.Note(context.Background(), "network.tap_hold", "flags")
		s.ReleaseHeldTap(context.Background())

		return nil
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
