//go:build linux

package network

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_FW_PER_OP_CONN=1 opens each slot firewall's netlink socket per
// operation, in the calling thread's namespace, instead of keeping one lasting
// socket per slot, the default. An idle pooled slot then holds no
// descriptor in the orchestrator, whose whole fd table every fork copies under
// its lock, about 800 descriptors on a node with a full pool.
// E2B_FW_ASYNC_CLOSE and E2B_FW_KEEPER_CLOSE only apply on top of it.
var fwPerOpConn = os.Getenv("E2B_FW_PER_OP_CONN") == "1"

// E2B_FW_ASYNC_CLOSE=1 makes ApplyRules and DenyEgress commit through a lasting
// connection and close it in the background after the commit; it only takes
// effect together with E2B_FW_PER_OP_CONN=1. A non-lasting connection opens and
// closes a netfilter netlink socket on every Flush, and the close makes
// nf_tables wait for the global transaction destroy work, which includes an RCU
// grace period: 10 to 20 ms each on a Kunpeng 950 host with 384 CPUs and RCU
// expedited grace periods on, and seconds of queueing when the closes pile up
// with FC exits. The pause-side prefetch harvest changes the rules twice per
// sandbox, so at 100 concurrent hundreds of threads get stuck here, holding up
// the resumes running at the same time. The commit itself does not wait for the
// grace period, so the rules take effect regardless of the background close.
var fwAsyncClose = os.Getenv("E2B_FW_ASYNC_CLOSE") == "1"

// E2B_FW_KEEPER_CLOSE=1 (on top of E2B_FW_PER_OP_CONN, with the tap keeper
// running) passes the lasting socket to the tap keeper before the background
// close. Firecracker is forked straight from the orchestrator, so a start
// forked while the socket is open copies it and closes the copy when it
// execs. When the background close comes first, that exec is the last close:
// the socket is released in the Firecracker start, which then waits behind
// the same RCU grace period as every other pending close, seconds when
// hundreds pile up during a burst of prefetch harvests. The keeper holds its
// copy past the fork-to-exec window, so the release always runs there.
// Creating and deleting the slot table (NewFirewall, Close), which otherwise
// flush through a transient socket closed on the calling thread, take the
// same route. ApplyRules and DenyEgress only flush through a lasting socket
// with E2B_FW_ASYNC_CLOSE as well; with both switches on, no firewall socket
// is ever released by a forked child.
var fwKeeperClose = os.Getenv("E2B_FW_KEEPER_CLOSE") == "1"

func keeperCloseActive() bool { return fwPerOpConn && fwKeeperClose && activeKeeper() != nil }

// E2B_FW_STICKY_CONN=1 (on top of E2B_FW_PER_OP_CONN) keeps one lasting socket
// per slot firewall, opened in the slot namespace by the first rule change,
// and commits every rule change and the table delete of the slot through it.
// The last close of a netfilter socket takes the commit_mutex of
// the socket's namespace and waits for the global nf_tables transaction
// destroy work, which includes an RCU grace period, while a commit takes the
// global nfnl_lock before the commit_mutex of its namespace. A commit to a
// namespace whose socket is still being released therefore stops every
// nftables commit on the node, for 5 to 8 s when Firecracker exits pile up
// grace periods. With a socket per operation, a slot's next commit can land in
// the release of the previous operation's socket: the keeper closes it 1 s
// after the commit, and a new slot is often taken, or a returned slot reset,
// about that long after its last commit. With the switch a slot closes its
// socket only where no commit to its namespace is expected soon: after the
// table delete, as the namespace goes away next, and when the pool hands the
// slot to a tenant without rules, whose next commit is its own update or the
// next tenant's Get, ReturnDelay later at the earliest. Only a slot whose last
// tenant had rules keeps a descriptor in the orchestrator; a new slot builds
// its table as before, and E2B_FW_CLOSE_GATE covers a tenant with rules that
// takes it within the release of that socket. E2B_FW_ASYNC_CLOSE no longer
// matters while a slot holds its socket. The socket is released the way
// lasting sockets are, through the tap keeper with E2B_FW_KEEPER_CLOSE.
var fwStickyConn = os.Getenv("E2B_FW_STICKY_CONN") == "1"

func stickyConnActive() bool { return fwPerOpConn && fwStickyConn }

// E2B_FW_STICKY_CT_FLUSH=1 (on top of E2B_FW_STICKY_CONN) empties the conntrack
// table of a deny-egress throwaway's slot namespace through the slot
// firewall's sticky connection, instead of through a netfilter socket of its
// own. Like every netfilter socket, that own socket is released under the
// namespace's commit_mutex, behind the global nf_tables transaction destroy
// work and its RCU grace period. A Firecracker start forked while the socket
// is open copies it, and when the orchestrator closes first, the exec of that
// start runs the release: on a Kunpeng 950 host a resume of the
// pause-resume prefetch harvest test waited 610 ms there while Firecracker
// exits held up grace periods, and eight harvest resumes committing at the
// same time went on only when it returned. The sticky connection is already
// open for the throwaway's deny-egress chain and is released the way lasting
// sockets are, so the flush adds no release.
var fwStickyCtFlush = os.Getenv("E2B_FW_STICKY_CT_FLUSH") == "1"

// ipctnlMsgCtDelete is IPCTNL_MSG_CT_DELETE of
// linux/netfilter/nfnetlink_conntrack.h.
const ipctnlMsgCtDelete = 2

// E2B_FW_CLOSE_GATE=1 (on top of E2B_FW_PER_OP_CONN) makes a slot firewall
// wait, before its next commit, until the kernel has processed the release of
// the last socket it left to a background close or to the tap keeper. That
// release holds the namespace's commit_mutex across the destroy work, and a
// commit queued behind it would hold the global nfnl_lock meanwhile; the
// firewall waits in user space instead, so commits to other namespaces carry
// on. The keeper gets a pipe write end in the same message, right after the
// socket, and closes the descriptors in order, so the read end reports EOF
// once the keeper's close of the socket, and the release it runs, has
// returned. A socket passed to the keeper is released passedFDCloseDelay
// (1 s) later at the earliest, so a commit right after one waits at least
// that long; with E2B_FW_STICKY_CONN that rarely happens. The wait ends early
// when the operation's context ends, and after closeGateMaxWait in any case.
var fwCloseGate = os.Getenv("E2B_FW_CLOSE_GATE") == "1"

func closeGateActive() bool { return fwPerOpConn && fwCloseGate }

// closeGateMaxWait bounds the wait for a pending close: longer than the 5 to
// 8 s stalls seen when Firecracker exits pile up grace periods, plus the
// keeper's 1 s delay.
var closeGateMaxWait = 10 * time.Second

// closeSignalLimit bounds how long a release waits for the keeper to close the
// pipe, so that a keeper that never does cannot pin the goroutine and the read
// end for good.
const closeSignalLimit = time.Minute

// newNftConn is nftables.New; tests replace it to dial a fake.
var newNftConn = nftables.New

// lastingRelease closes a lasting connection in the background, see
// releaseLasting.
type lastingRelease func(track bool, after <-chan struct{}) <-chan struct{}

// newLastingConn opens a lasting netlink connection in the calling thread's
// namespace. release closes it in the background, passing the socket to the
// tap keeper first when the keeper close is active.
func newLastingConn() (*nftables.Conn, lastingRelease, error) {
	sockFD := -1
	opts := []nftables.ConnOption{nftables.AsLasting()}
	if keeperCloseActive() {
		opts = append(opts, nftables.WithSockOptions(dupSocketFD(&sockFD)))
	}
	conn, err := newNftConn(opts...)
	if err != nil {
		if sockFD >= 0 {
			unix.Close(sockFD)
		}
		// The caller goes on with a transient conn and a synchronous close.
		fallback.Note(nil, "network.fw_conn", "lasting") //nolint:staticcheck // no ctx here

		return nil, nil, err
	}

	return conn, func(track bool, after <-chan struct{}) <-chan struct{} {
		return releaseLasting(conn, sockFD, track, after)
	}, nil
}

// newStickyConn opens the sticky connection of a slot firewall in the calling
// thread's namespace (E2B_FW_STICKY_CONN). It also returns the netlink socket,
// so that a release can duplicate it for the tap keeper then instead of
// holding a duplicate all along.
func newStickyConn() (*nftables.Conn, *netlink.Conn, error) {
	var nl *netlink.Conn
	conn, err := newNftConn(nftables.AsLasting(), nftables.WithSockOptions(func(c *netlink.Conn) error {
		nl = c

		return nil
	}))
	if err != nil {
		return nil, nil, err
	}

	return conn, nl, nil
}

// releaseStickyConn releases a sticky connection with releaseLasting,
// duplicating its socket for the tap keeper when the keeper close is active.
func releaseStickyConn(conn *nftables.Conn, nl *netlink.Conn, track bool, after <-chan struct{}) <-chan struct{} {
	sockFD := -1
	if nl != nil && keeperCloseActive() {
		_ = dupSocketFD(&sockFD)(nl)
	}

	return releaseLasting(conn, sockFD, track, after)
}

// releaseLasting closes conn in the background. When sockFD is a duplicate of
// its socket, the socket is passed to the tap keeper first and sockFD closed.
// With track and the close gate active it returns a channel that is closed
// once the kernel has processed the release of the socket and after, when not
// nil, is closed as well; otherwise it returns nil.
func releaseLasting(conn *nftables.Conn, sockFD int, track bool, after <-chan struct{}) <-chan struct{} {
	if !track || !closeGateActive() {
		go func() {
			if sockFD >= 0 {
				handOffToKeeper(sockFD)
			}
			_ = conn.CloseLasting()
		}()

		return nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)

		var signal *os.File
		if sockFD >= 0 {
			// The keeper closes the pipe write end after the socket. Without
			// a pipe the gate only waits for the close below.
			var w int
			var err error
			if signal, w, err = newCloseSignal(); err == nil {
				handOffToKeeper(sockFD, w)
			} else {
				handOffToKeeper(sockFD)
			}
		}

		// Unless the keeper took a copy, this close is the last one and
		// returns once the kernel has processed the release.
		_ = conn.CloseLasting()

		if signal != nil {
			waitCloseSignal(signal)
		}
		if after != nil {
			<-after
		}
	}()

	return done
}

// newCloseSignal returns the read end and the write end of a pipe for the
// close gate: the read end reports EOF once every copy of the write end is
// closed.
func newCloseSignal() (*os.File, int, error) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, -1, err
	}

	return os.NewFile(uintptr(p[0]), "fw-close-signal"), p[1], nil
}

// waitCloseSignal reads the pipe until EOF, or for closeSignalLimit at most,
// and closes it.
func waitCloseSignal(r *os.File) {
	defer r.Close()

	_ = r.SetReadDeadline(time.Now().Add(closeSignalLimit))
	_, _ = io.Copy(io.Discard, r)
}

// recordPendingClose records the channel of a tracked release for the close
// gate. The caller holds fw.mu.
func (fw *Firewall) recordPendingClose(done <-chan struct{}) {
	if done != nil {
		fw.pendingClose = done
	}
}

// waitPendingClose waits until the kernel has processed the release of the
// last socket this firewall left to the background or the keeper
// (E2B_FW_CLOSE_GATE), so that the commit that follows does not wait for the
// namespace's commit_mutex holding the global nfnl_lock. It returns an error
// when ctx ends first, and nil with a warning after closeGateMaxWait. The
// caller holds fw.mu.
func (fw *Firewall) waitPendingClose(ctx context.Context) error {
	pending := fw.pendingClose
	if pending == nil {
		return nil
	}

	select {
	case <-pending:
		fw.pendingClose = nil

		return nil
	default:
	}

	timer := time.NewTimer(closeGateMaxWait)
	defer timer.Stop()

	select {
	case <-pending:
		fw.pendingClose = nil

		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the release of the previous firewall socket: %w", ctx.Err())
	case <-timer.C:
		logger.L().Warn(ctx, "firewall socket release still pending, committing anyway",
			zap.String("tap_interface", fw.tapInterface), zap.Duration("waited", closeGateMaxWait))

		return nil
	}
}

// useSticky returns the sticky connection (E2B_FW_STICKY_CONN), opening it in
// the calling thread's namespace, the slot namespace callers have entered,
// when none is held. It returns nil when the connection cannot be opened. The
// caller holds fw.mu.
func (fw *Firewall) useSticky() *nftables.Conn {
	if fw.sticky == nil {
		conn, nl, err := newStickyConn()
		if err != nil {
			fallback.Note(nil, "network.fw_conn", "sticky") //nolint:staticcheck // no ctx here

			return nil
		}
		fw.sticky, fw.stickyNL = conn, nl
	}

	return fw.sticky
}

// releaseStickyLocked drops the sticky connection, if one is held, and closes
// it the way lasting connections are closed. With track the release is
// recorded for the close gate. The caller holds fw.mu.
func (fw *Firewall) releaseStickyLocked(track bool) {
	if fw.sticky == nil {
		return
	}

	done := releaseStickyConn(fw.sticky, fw.stickyNL, track, fw.pendingClose)
	fw.sticky, fw.stickyNL = nil, nil
	fw.recordPendingClose(done)
}

// releaseSticky releases the sticky connection of a slot that is handed to a
// tenant without rules, see E2B_FW_STICKY_CONN.
func (fw *Firewall) releaseSticky() {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	fw.releaseStickyLocked(true)
}

// flushConntrack empties the conntrack table of the slot namespace through the
// sticky connection (E2B_FW_STICKY_CT_FLUSH), opening it in the calling
// thread's namespace, the slot namespace the caller has entered, when none is
// held. It sends the request netlink.ConntrackTableFlush sends. It reports
// false when the switch is off, when no sticky connection can be opened, or
// when the request fails, which also releases the connection as a failed
// commit does; the caller then flushes through a socket of its own.
func (fw *Firewall) flushConntrack(ctx context.Context) bool {
	if !fwStickyCtFlush || !stickyConnActive() {
		return false
	}

	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useSticky() == nil || fw.stickyNL == nil {
		return false
	}

	_, err := fw.stickyNL.Execute(netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType(unix.NFNL_SUBSYS_CTNETLINK<<8 | ipctnlMsgCtDelete),
			Flags: netlink.Request | netlink.Acknowledge,
		},
		// struct nfgenmsg: family AF_INET, version NFNETLINK_V0, res_id 0
		Data: []byte{unix.AF_INET, unix.NFNETLINK_V0, 0, 0},
	})
	if err != nil {
		logger.L().Warn(ctx, "firewall: conntrack flush through the sticky conn failed, flushing through a socket of its own",
			zap.String("tap_interface", fw.tapInterface), zap.Error(err))
		fw.releaseStickyLocked(true)

		return false
	}

	return true
}

// lastingConnForFlush swaps in a lasting connection for this operation: the
// sticky one under E2B_FW_STICKY_CONN, which stays open, or under fwAsyncClose
// a new one (opened in the slot namespace the calling thread is in). It
// returns a finish function that swaps the original connection back and
// closes a new lasting connection in the background. The caller holds fw.mu.
func (fw *Firewall) lastingConnForFlush() func() {
	if stickyConnActive() {
		if sticky := fw.useSticky(); sticky != nil {
			orig := fw.conn
			fw.conn = sticky

			return func() { fw.conn = orig }
		}
	}

	if !fwAsyncClose || !fwPerOpConn {
		return func() {}
	}

	conn, release, err := newLastingConn()
	if err != nil {
		return func() {}
	}

	orig := fw.conn
	fw.conn = conn

	return func() {
		fw.conn = orig
		fw.recordPendingClose(release(true, fw.pendingClose))
	}
}

// dupSocketFD returns a socket option that stores a close-on-exec duplicate
// of the netlink socket in *fd, leaving *fd unchanged if that fails.
func dupSocketFD(fd *int) nftables.SockOption {
	return func(c *netlink.Conn) error {
		rc, err := c.SyscallConn()
		if err != nil {
			return nil
		}
		_ = rc.Control(func(s uintptr) {
			if d, err := unix.FcntlInt(s, unix.F_DUPFD_CLOEXEC, 0); err == nil {
				*fd = d
			}
		})

		return nil
	}
}

// inSlotNamespace reports whether the conn is still the lasting socket opened
// in the slot namespace, or a sticky one is held, so that deleting the table
// needs no namespace switch.
func (fw *Firewall) inSlotNamespace() bool {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	return fw.lasting || fw.sticky != nil
}

// closeConn closes the lasting netlink socket only, for a slot namespace that
// is already gone and took the table with it. Left open, the socket would keep
// that namespace alive.
func (fw *Firewall) closeConn() error {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	fw.releaseStickyLocked(false)

	return fw.conn.CloseLasting()
}

// resetPerOpConn is resetConn for E2B_FW_PER_OP_CONN, which dials per operation.
func (fw *Firewall) resetPerOpConn(ctx context.Context) error {
	// The sticky conn may hold the failed batch or its error as well.
	fw.releaseStickyLocked(true)

	conn, err := newNftConn()
	if err != nil {
		// Keep the old conn rather than storing nil and panicking on next use;
		// the firewall is left in a degraded state.
		logger.L().Error(ctx, "firewall nftables conn reset failed; reusing the old conn",
			zap.String("tap_interface", fw.tapInterface), zap.Error(err))

		return fmt.Errorf("open nftables conn: %w", err)
	}

	fw.conn = conn
	logger.L().Warn(ctx, "firewall nftables conn reset after apply failure",
		zap.String("tap_interface", fw.tapInterface))

	return nil
}

// firewallExt holds the Firewall fields this tree adds.
type firewallExt struct {
	// lasting is set while conn is a lasting socket, opened in the slot
	// namespace by NewFirewall or resetConn. A transient conn dials each
	// operation in the calling thread's namespace.
	lasting bool

	// sticky is the lasting connection kept across operations with
	// E2B_FW_STICKY_CONN, opened in the slot namespace; nil while none is
	// held. conn stays the transient connection, and each operation swaps
	// sticky in. stickyNL is its netlink socket, duplicated for the tap
	// keeper when it is released.
	sticky   *nftables.Conn
	stickyNL *netlink.Conn

	// pendingClose is closed once the kernel has processed the release of the
	// last socket the firewall left to a background close or the tap keeper
	// (E2B_FW_CLOSE_GATE); nil when there is nothing to wait for.
	pendingClose <-chan struct{}
}

// firewallConnOptions are the options of the conn NewFirewall opens. With
// E2B_FW_PER_OP_CONN the conn is not lasting: the netlink socket is opened per
// operation in the calling thread's namespace. Callers run all firewall
// operations inside the slot namespace either way.
func firewallConnOptions() []nftables.ConnOption {
	if fwPerOpConn {
		return nil
	}

	return []nftables.ConnOption{nftables.AsLasting()}
}

// buildConn returns the conn NewFirewall builds and flushes the table through.
// With the keeper close it is a lasting conn released through the tap keeper,
// and the firewall keeps the transient conn. A new slot does not keep it as its
// sticky conn (E2B_FW_STICKY_CONN): the pool keeps hundreds of new slots, and
// each would hold a descriptor that every fork copies. The close gate covers a
// tenant with rules that gets the slot before that release is done.
func buildConn(conn *nftables.Conn) (*nftables.Conn, lastingRelease) {
	if keeperCloseActive() {
		if lc, release, err := newLastingConn(); err == nil {
			return lc, release
		}
	}

	return conn, nil
}

// releaseBuildOnError releases the build conn of a NewFirewall that fails.
func releaseBuildOnError(err *error, release lastingRelease) {
	if *err != nil && release != nil {
		release(false, nil)
	}
}

// finishBuild switches a new firewall from the build conn to conn and records
// the release of the build conn.
func (fw *Firewall) finishBuild(conn *nftables.Conn, release lastingRelease) {
	fw.conn = conn
	fw.lasting = !fwPerOpConn
	if release != nil {
		fw.recordPendingClose(release(true, nil))
	}
}

// deleteConn returns the conn Close deletes the table through and the function
// that releases it: the sticky conn, or a lasting conn with the keeper close,
// or else fw.conn. The release is not tracked: the firewall is dropped after
// Close, and a pooled slot's namespace is deleted next. It first waits, bounded,
// for the release of a socket left to the background.
func (fw *Firewall) deleteConn() (*nftables.Conn, func()) {
	_ = fw.waitPendingClose(context.Background())

	if fw.sticky != nil {
		return fw.sticky, func() { fw.releaseStickyLocked(false) }
	}
	if keeperCloseActive() {
		if lc, release, err := newLastingConn(); err == nil {
			return lc, func() { release(false, nil) }
		}
	}

	return fw.conn, func() {}
}

// establishedMatch is the match of the ESTABLISHED/RELATED accept rule. With
// replyOnly (DenyEgress) it accepts only packets in the reply direction, that
// is, of connections opened into the guest: what the guest sends on
// connections it opened is in the original direction and dropped, including
// connections a previous tenant of the slot opened that conntrack still
// tracks, which a throwaway resumed from that tenant's memory would otherwise
// carry on.
func (fw *Firewall) establishedMatch(replyOnly bool) []expr.Any {
	const ctDirReply = 1 // IP_CT_DIR_REPLY

	match := fw.tapIfaceMatch()
	if replyOnly {
		match = append(match,
			// Load CT direction and check it is the reply direction
			&expr.Ct{Key: expr.CtKeyDIRECTION, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{ctDirReply}},
		)
	}

	return match
}
