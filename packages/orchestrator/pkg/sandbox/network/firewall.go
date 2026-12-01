//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/gaissmai/extnetip"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
	"github.com/ngrok/firewall_toolkit/pkg/expressions"
	"github.com/ngrok/firewall_toolkit/pkg/set"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	sandbox_network "github.com/e2b-dev/infra/packages/shared/pkg/sandbox-network"
)

const tableName = "slot-firewall"

// fwPerOpConn opens the slot firewall's netlink socket per operation, so an idle pooled slot holds no descriptor.
var fwPerOpConn = os.Getenv("E2B_FW_PER_OP_CONN") == "1"

// fwAsyncClose commits through a lasting socket closed in the background, after the rules have taken effect.
var fwAsyncClose = os.Getenv("E2B_FW_ASYNC_CLOSE") == "1"

// fwKeeperClose has the tap keeper close lasting sockets, so a Firecracker forked meanwhile never runs their release.
var fwKeeperClose = os.Getenv("E2B_FW_KEEPER_CLOSE") == "1"

func keeperCloseActive() bool { return fwPerOpConn && fwKeeperClose && activeKeeper() != nil }

// fwStickyConn keeps one lasting socket per slot firewall, so a commit does not land in the previous one's release.
var fwStickyConn = os.Getenv("E2B_FW_STICKY_CONN") == "1"

func stickyConnActive() bool { return fwPerOpConn && fwStickyConn }

// fwStickyCtFlush flushes a deny-egress throwaway's conntrack table through the sticky socket, not one of its own.
var fwStickyCtFlush = os.Getenv("E2B_FW_STICKY_CT_FLUSH") == "1"

// ipctnlMsgCtDelete is IPCTNL_MSG_CT_DELETE of linux/netfilter/nfnetlink_conntrack.h.
const ipctnlMsgCtDelete = 2

// fwCloseGate makes a slot firewall wait, before its next commit, until the last socket it left behind is released.
var fwCloseGate = os.Getenv("E2B_FW_CLOSE_GATE") == "1"

func closeGateActive() bool { return fwPerOpConn && fwCloseGate }

// closeGateMaxWait bounds the wait for a pending close, past the keeper's 1 s delay.
var closeGateMaxWait = 10 * time.Second

// closeSignalLimit bounds the wait for the keeper to close the pipe, so a keeper that never does pins nothing for good.
const closeSignalLimit = time.Minute

// newNftConn is nftables.New; tests replace it to dial a fake.
var newNftConn = nftables.New

// lastingRelease closes a lasting connection in the background, see releaseLasting.
type lastingRelease func(track bool, after <-chan struct{}) <-chan struct{}

// newLastingConn opens a lasting netlink connection in the calling thread's namespace; release closes it in the
// background, passing the socket to the tap keeper first when the keeper close is active.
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

// newStickyConn opens a sticky connection in the calling thread's namespace. It also returns the netlink socket,
// so that a release can duplicate it for the tap keeper then rather than hold a duplicate all along.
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

// releaseStickyConn releases a sticky connection with releaseLasting, duplicating its socket for the keeper close.
func releaseStickyConn(conn *nftables.Conn, nl *netlink.Conn, track bool, after <-chan struct{}) <-chan struct{} {
	sockFD := -1
	if nl != nil && keeperCloseActive() {
		_ = dupSocketFD(&sockFD)(nl)
	}

	return releaseLasting(conn, sockFD, track, after)
}

// releaseLasting closes conn in the background, first passing sockFD, a duplicate of its socket if >= 0, to the tap
// keeper. With track and the close gate active it returns a channel closed once the kernel has processed the release
// and after, when not nil, is closed too; otherwise nil.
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
			// The keeper closes the pipe write end after the socket; without a pipe the gate waits for the close below.
			var w int
			var err error
			if signal, w, err = newCloseSignal(); err == nil {
				handOffToKeeper(sockFD, w)
			} else {
				handOffToKeeper(sockFD)
			}
		}
		// Unless the keeper took a copy, this close is the last and returns once the kernel has processed the release.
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

// newCloseSignal returns a close-gate pipe: the read end reports EOF once every copy of the write end is closed.
func newCloseSignal() (*os.File, int, error) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, -1, err
	}

	return os.NewFile(uintptr(p[0]), "fw-close-signal"), p[1], nil
}

// waitCloseSignal reads the pipe until EOF, or for closeSignalLimit at most, and closes it.
func waitCloseSignal(r *os.File) {
	defer r.Close()
	_ = r.SetReadDeadline(time.Now().Add(closeSignalLimit))
	_, _ = io.Copy(io.Discard, r)
}

// recordPendingClose records the channel of a tracked release for the close gate. The caller holds fw.mu.
func (fw *Firewall) recordPendingClose(done <-chan struct{}) {
	if done != nil {
		fw.pendingClose = done
	}
}

// waitPendingClose waits until the kernel has processed the release of the last socket the firewall left, so that the
// next commit does not wait for the namespace's commit_mutex holding the global nfnl_lock. The caller holds fw.mu.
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

// useSticky returns the sticky connection, opening it in the calling thread's namespace, which is the slot's, when none
// is held; nil when it cannot be opened. The caller holds fw.mu.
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

// releaseStickyLocked releases the sticky connection, if any, like lasting ones; with track the gate waits for it.
func (fw *Firewall) releaseStickyLocked(track bool) {
	if fw.sticky == nil {
		return
	}
	done := releaseStickyConn(fw.sticky, fw.stickyNL, track, fw.pendingClose)
	fw.sticky, fw.stickyNL = nil, nil
	fw.recordPendingClose(done)
}

// releaseSticky releases the sticky connection of a slot handed to a tenant without rules.
func (fw *Firewall) releaseSticky() {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.releaseStickyLocked(true)
}

// flushConntrack empties the conntrack table of the slot namespace through the sticky connection, sending the request
// netlink.ConntrackTableFlush sends. It reports false when the switch is off, no sticky connection opens or the request
// fails, which also releases the connection as a failed commit does.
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

// lastingConnForFlush swaps in a lasting connection for this operation: the sticky one, which stays open, or with
// fwAsyncClose a new one, closed in the background by the returned finish function. The caller holds fw.mu.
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

// dupSocketFD returns a socket option that stores a close-on-exec duplicate of the netlink socket in *fd, if it can.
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

type Firewall struct {
	// mu serializes the shared conn buffer, which is committed on Flush().
	mu sync.Mutex

	conn  *nftables.Conn
	table *nftables.Table

	// lasting is set while conn is a lasting socket opened in the slot namespace; a transient conn dials per operation.
	lasting bool
	// sticky is the lasting connection kept across operations, opened in the slot namespace and swapped in for conn by
	// each operation; nil while none is held. stickyNL is its netlink socket, duplicated for the tap keeper on release.
	sticky   *nftables.Conn
	stickyNL *netlink.Conn
	// pendingClose is closed once the kernel has released the last socket the firewall left; nil if there is none.
	pendingClose <-chan struct{}
	// Filter chain in PREROUTING
	filterChain *nftables.Chain

	predefinedDenySet  set.Set
	predefinedAllowSet set.Set

	userDenySet  set.Set
	userAllowSet set.Set

	tapInterface string

	allowedRanges []string
	deniedRanges  []string

	// userRulesAllProtocols makes the user allow/deny rules (chain rules 4/5)
	// match all protocols instead of only non-TCP. Used in external-netns
	// (CNI) mode, where no TCP egress proxy is installed and the nftables
	// rules are the only enforcement point for user egress policies.
	userRulesAllProtocols bool
}

func NewFirewall(tapIf string, orchestratorInternalIP string, extraAllowedCIDRs, extraDeniedCIDRs []string, userRulesAllProtocols bool) (_ *Firewall, err error) {
	// A per-operation conn dials in the calling thread's namespace; callers run all firewall operations in the slot's.
	var opts []nftables.ConnOption
	if !fwPerOpConn {
		opts = append(opts, nftables.AsLasting())
	}
	conn, err := newNftConn(opts...)
	if err != nil {
		return nil, fmt.Errorf("new nftables conn: %w", err)
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, conn.CloseLasting())
		}
	}()

	// With the keeper close, the table is built through a lasting conn released through the tap keeper, not kept as
	// the sticky conn: each of the hundreds of pooled new slots would hold a descriptor that every fork copies.
	build := conn
	var release lastingRelease
	if keeperCloseActive() {
		if lc, rel, lerr := newLastingConn(); lerr == nil {
			build, release = lc, rel
			defer func() {
				if err != nil {
					release(false, nil)
				}
			}()
		}
	}
	table := build.AddTable(&nftables.Table{
		Name:   tableName,
		Family: nftables.TableFamilyINet,
	})

	// Filter chain in PREROUTING
	// This handles: allow/deny decisions for traffic from the tap interface
	policy := nftables.ChainPolicyAccept
	filterChain := build.AddChain(&nftables.Chain{
		Name:     "PREROUTE_FILTER",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityRef(-150),
		Policy:   &policy,
	})

	// Create deny-set and allow-set
	alwaysDenySet, err := set.New(build, table, "filtered_always_denylist", nftables.TypeIPAddr)
	if err != nil {
		return nil, fmt.Errorf("new deny set: %w", err)
	}
	alwaysAllowSet, err := set.New(build, table, "filtered_always_allowlist", nftables.TypeIPAddr)
	if err != nil {
		return nil, fmt.Errorf("new allow set: %w", err)
	}

	denySet, err := set.New(build, table, "filtered_denylist", nftables.TypeIPAddr)
	if err != nil {
		return nil, fmt.Errorf("new deny set: %w", err)
	}
	allowSet, err := set.New(build, table, "filtered_allowlist", nftables.TypeIPAddr)
	if err != nil {
		return nil, fmt.Errorf("new allow set: %w", err)
	}

	controlIP := fmt.Sprintf("%s/32", orchestratorInternalIP)

	fw := &Firewall{
		conn:               build,
		table:              table,
		lasting:            !fwPerOpConn,
		predefinedDenySet:  alwaysDenySet,
		predefinedAllowSet: alwaysAllowSet,
		userDenySet:        denySet,
		userAllowSet:       allowSet,
		tapInterface:       tapIf,
		allowedRanges: append(
			[]string{controlIP},
			extraAllowedCIDRs...,
		),
		deniedRanges:          extraDeniedCIDRs,
		userRulesAllProtocols: userRulesAllProtocols,
		filterChain:           filterChain,
	}

	// Install default rules and initial set data in a single flush.
	fw.installRules(false)
	if err := fw.bufferUserRules(nil, nil); err != nil {
		return nil, fmt.Errorf("error while configuring initial data: %w", err)
	}
	if err := fw.conn.Flush(); err != nil {
		return nil, fmt.Errorf("flush initial firewall rules: %w", err)
	}
	fw.conn = conn
	if release != nil {
		fw.recordPendingClose(release(true, nil))
	}

	return fw, nil
}

func (fw *Firewall) Close() error {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	// No context here; the wait is bounded.
	_ = fw.waitPendingClose(context.Background())
	// The release of the sticky or lasting conn for the delete is not tracked: the firewall is dropped after Close,
	// and a pooled slot's namespace is deleted next.
	orig := fw.conn
	del := orig
	if fw.sticky != nil {
		del = fw.sticky
		defer fw.releaseStickyLocked(false)
	} else if keeperCloseActive() {
		if lc, release, err := newLastingConn(); err == nil {
			del = lc
			defer release(false, nil)
		}
	}
	del.DelTable(&nftables.Table{
		Name:   tableName,
		Family: nftables.TableFamilyINet,
	})
	deleteErr := del.Flush()
	if errors.Is(deleteErr, unix.ENOENT) {
		deleteErr = nil
	}

	return errors.Join(deleteErr, orig.CloseLasting())
}

// inSlotNamespace reports whether the firewall holds a socket of the slot namespace, so deleting needs no setns.
func (fw *Firewall) inSlotNamespace() bool {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	return fw.lasting || fw.sticky != nil
}

// closeConn closes only the sockets, for a slot namespace already gone with its table, which they would keep alive.
func (fw *Firewall) closeConn() error {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.releaseStickyLocked(false)

	return fw.conn.CloseLasting()
}

// resetConn replaces fw.conn with a fresh netlink connection, discarding
// buffered messages and any sticky serialization error — nftables.Conn has no
// API for that (see https://github.com/google/nftables/pull/324).
func (fw *Firewall) resetConn(ctx context.Context) error {
	if !fwPerOpConn {
		return fw.resetLastingConn(ctx)
	}
	// The sticky conn may hold the failed batch or its error as well.
	fw.releaseStickyLocked(true)
	conn, err := newNftConn()
	if err != nil {
		// Keep the old conn rather than storing nil and panicking on next use; the firewall is left degraded.
		logger.L().Error(ctx, "firewall nftables conn reset failed; reusing the old conn",
			zap.String("tap_interface", fw.tapInterface), zap.Error(err))

		return fmt.Errorf("open nftables conn: %w", err)
	}
	fw.conn = conn
	logger.L().Warn(ctx, "firewall nftables conn reset after apply failure",
		zap.String("tap_interface", fw.tapInterface))

	return nil
}

// resetLastingConn is resetConn for the lasting conn of each slot.
func (fw *Firewall) resetLastingConn(ctx context.Context) error {
	closeErr := fw.conn.CloseLasting()

	conn, err := nftables.New(nftables.AsLasting())
	if err != nil {
		err = fmt.Errorf("open new lasting nftables conn: %w", err)

		// Fall back to a transient conn.
		var transientErr error
		conn, transientErr = nftables.New()
		if transientErr != nil {
			err = errors.Join(err, fmt.Errorf("open transient nftables conn: %w", transientErr))
		}
	}

	resetErr := errors.Join(closeErr, err)
	switch {
	case conn == nil:
		// Both the lasting and transient constructors failed. Keep the old
		// (already closed, possibly poisoned) conn rather than storing nil and
		// panicking on next use; the firewall is left in a degraded state.
		// Closed, it dials per operation like a transient conn.
		fw.lasting = false
		logger.L().Error(ctx, "firewall nftables conn reset failed; reusing the old conn",
			zap.String("tap_interface", fw.tapInterface), zap.Error(resetErr))
	case resetErr != nil:
		fw.conn = conn
		fw.lasting = err == nil
		logger.L().Error(ctx, "firewall nftables conn reset after apply failure encountered errors",
			zap.String("tap_interface", fw.tapInterface), zap.Error(resetErr))
	default:
		fw.conn = conn
		fw.lasting = err == nil
		logger.L().Warn(ctx, "firewall nftables conn reset after apply failure",
			zap.String("tap_interface", fw.tapInterface))
	}

	return resetErr
}

// tapIfaceMatch returns expressions that match packets from the tap interface.
func (fw *Firewall) tapIfaceMatch() []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
		&expr.Cmp{
			Register: 1,
			Op:       expr.CmpOpEq,
			Data:     append([]byte(fw.tapInterface), 0), // null-terminated interface name
		},
	}
}

// accept returns an expression that accepts the packet.
func accept() []expr.Any {
	return []expr.Any{
		&expr.Verdict{Kind: expr.VerdictAccept},
	}
}

// addSetFilterRule adds a filter rule that matches destination IPs in a set.
// If drop is true, packets are dropped. Otherwise, they are accepted.
// This applies to ALL protocols.
func (fw *Firewall) addSetFilterRule(ipSet *nftables.Set, drop bool) {
	var verdict []expr.Any
	if drop {
		verdict = []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	} else {
		verdict = accept()
	}

	fw.conn.AddRule(&nftables.Rule{
		Table: fw.table,
		Chain: fw.filterChain,
		Exprs: append(append(fw.tapIfaceMatch(),
			expressions.IPv4DestinationAddress(1),
			expressions.IPSetLookUp(ipSet, 1)),
			verdict...,
		),
	})
}

// addNonTCPSetFilterRule adds a filter rule that matches ONLY non-TCP traffic to destinations in a set.
// If drop is true, packets are dropped. Otherwise, they are accepted.
// TCP traffic is NOT affected by this rule (iptables REDIRECT handles TCP traffic).
func (fw *Firewall) addNonTCPSetFilterRule(ipSet *nftables.Set, drop bool) {
	var verdict []expr.Any
	if drop {
		verdict = []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	} else {
		verdict = accept()
	}

	fw.conn.AddRule(&nftables.Rule{
		Table: fw.table,
		Chain: fw.filterChain,
		Exprs: append(append(fw.tapIfaceMatch(),
			// Match non-TCP protocol (protocol != TCP)
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{
				Op:       expr.CmpOpNeq,
				Register: 1,
				Data:     []byte{unix.IPPROTO_TCP},
			},
			// Check dest in set
			expressions.IPv4DestinationAddress(1),
			expressions.IPSetLookUp(ipSet, 1)),
			verdict...,
		),
	})
}

// addEstablishedAcceptRule buffers a rule that accepts ESTABLISHED/RELATED
// return traffic from the tap interface, so response packets are allowed even
// when the source sits in a deny set; with replyOnly, only replies on
// connections opened into the guest. Buffer-only; the caller flushes.
func (fw *Firewall) addEstablishedAcceptRule(replyOnly bool) {
	const ctDirReply = 1 // IP_CT_DIR_REPLY
	match := fw.tapIfaceMatch()
	if replyOnly {
		match = append(match,
			&expr.Ct{Key: expr.CtKeyDIRECTION, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{ctDirReply}},
		)
	}
	fw.conn.AddRule(&nftables.Rule{
		Table: fw.table,
		Chain: fw.filterChain,
		Exprs: append(append(match,
			// Load CT state
			&expr.Ct{Key: expr.CtKeySTATE, Register: 1},
			// Check ESTABLISHED or RELATED
			&expr.Bitwise{
				SourceRegister: 1,
				DestRegister:   1,
				Len:            4,
				Mask:           binaryutil.NativeEndian.PutUint32(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED),
				Xor:            binaryutil.NativeEndian.PutUint32(0),
			},
			&expr.Cmp{
				Op:       expr.CmpOpNeq,
				Register: 1,
				Data:     binaryutil.NativeEndian.PutUint32(0),
			}),
			accept()...,
		),
	})
}

// addTapDropRule buffers a rule that drops every packet from the tap interface,
// regardless of protocol or destination. Buffer-only; the caller flushes.
func (fw *Firewall) addTapDropRule() {
	fw.conn.AddRule(&nftables.Rule{
		Table: fw.table,
		Chain: fw.filterChain,
		Exprs: append(fw.tapIfaceMatch(),
			&expr.Verdict{Kind: expr.VerdictDrop},
		),
	})
}

// installRules buffers the filter chain rules. When byop is true, Rule 3 drops
// non-TCP only (TCP shifts to the userspace SOCKS5 proxy); otherwise it drops
// all protocols. Buffer-only; the caller must Flush.
func (fw *Firewall) installRules(byop bool) {
	// FILTER CHAIN (PREROUTING, priority -150)
	//   1. ESTABLISHED/RELATED → accept
	//   2. predefinedAllowSet → accept (all protocols)
	//   3. predefinedDenySet → DROP (all protocols, or non-TCP only when byop)
	//   4. userAllowSet → accept (non-TCP only, or all protocols in external netns mode)
	//   5. userDenySet → DROP (non-TCP only, or all protocols in external netns mode)
	//   6. Default: ACCEPT (native mode: TCP handled by iptables REDIRECT in host netns)

	// Rule 1: Allow ESTABLISHED/RELATED connections - all protocols
	// This ensures response packets are allowed even if the source is in predefinedDenySet
	fw.addEstablishedAcceptRule(false)

	// Rule 2: predefinedAllowSet → accept (all protocols)
	fw.addSetFilterRule(fw.predefinedAllowSet.Set(), false)

	// Rule 3: predefinedDenySet → DROP (all protocols, or non-TCP only in BYOP).
	if byop {
		fw.addNonTCPSetFilterRule(fw.predefinedDenySet.Set(), true)
	} else {
		fw.addSetFilterRule(fw.predefinedDenySet.Set(), true)
	}

	// Rule 4: userAllowSet → accept
	// Rule 5: userDenySet → DROP
	// In the default (native) mode these rules only match non-TCP traffic and
	// TCP is handled by the egress proxy (iptables REDIRECT). In external
	// netns (CNI) mode no TCP proxy exists, so the rules match all protocols.
	if fw.userRulesAllProtocols {
		fw.addSetFilterRule(fw.userAllowSet.Set(), false)
		fw.addSetFilterRule(fw.userDenySet.Set(), true)
	} else {
		fw.addNonTCPSetFilterRule(fw.userAllowSet.Set(), false)
		fw.addNonTCPSetFilterRule(fw.userDenySet.Set(), true)
	}

	// Default policy: ACCEPT
	// - Non-TCP not in user sets: allowed (default policy)
	// - TCP: iptables REDIRECT handles TCP traffic to proxy
}

// bufferUserRules buffers a full replacement of every firewall set.
// Buffer-only; the caller flushes.
func (fw *Firewall) bufferUserRules(allowedCIDRs, deniedCIDRs []string) error {
	// 1. Reset predefined deny set to default blocked ranges (buffered, no flush).
	denyCIDRs := append([]string{}, sandbox_network.DeniedSandboxCIDRs...)
	denyCIDRs = append(denyCIDRs, fw.deniedRanges...)
	denySetData, err := set.AddressStringsToSetData(denyCIDRs)
	if err != nil {
		return fmt.Errorf("parse deny CIDRs: %w", err)
	}
	if err := fw.predefinedDenySet.ClearAndAddElements(fw.conn, denySetData); err != nil {
		return fmt.Errorf("reset predefined deny set: %w", err)
	}

	// 2. Reset predefined allow set to allowedRanges (buffered, no flush).
	allowedSetData, err := set.AddressStringsToSetData(fw.allowedRanges)
	if err != nil {
		return fmt.Errorf("parse initial allowed CIDRs: %w", err)
	}
	if err := fw.predefinedAllowSet.ClearAndAddElements(fw.conn, allowedSetData); err != nil {
		return fmt.Errorf("reset predefined allow set: %w", err)
	}

	// 3. Replace user deny set with new denied CIDRs (buffered, no flush).
	if err := clearAndReplaceCIDRs(fw.conn, fw.userDenySet, deniedCIDRs); err != nil {
		return fmt.Errorf("replace user deny set: %w", err)
	}

	// 4. Replace user allow set with new allowed CIDRs (buffered, no flush).
	if err := clearAndReplaceCIDRs(fw.conn, fw.userAllowSet, allowedCIDRs); err != nil {
		return fmt.Errorf("replace user allow set: %w", err)
	}

	return nil
}

// ApplyRules reinstalls the filter chain in the given BYOP mode and replaces
// all firewall sets, committed in a single atomic flush so the kernel never
// holds the new Rule 3 mode with stale user sets. The chain is always rebuilt
// from scratch; on flush failure the kernel keeps the previous ruleset and no
// in-memory state can desync from it.
//
// On any failure the conn is replaced via resetConn, so a poisoned batch can
// never leak into a later flush.
func (fw *Firewall) ApplyRules(ctx context.Context, byop bool, allowedCIDRs, deniedCIDRs []string) (err error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	// Before anything is buffered, so that a context ending in the wait leaves nothing to discard.
	if err = fw.waitPendingClose(ctx); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, fw.resetConn(ctx))
		}
	}()
	defer fw.lastingConnForFlush()()

	fw.conn.FlushChain(fw.filterChain)
	fw.installRules(byop)
	if err := fw.bufferUserRules(allowedCIDRs, deniedCIDRs); err != nil {
		return err
	}

	if err := fw.conn.Flush(); err != nil {
		return fmt.Errorf("flush atomic rule application: %w", err)
	}

	return nil
}

// DenyEgress rebuilds the filter chain so that every packet originating from
// the guest (the tap interface) is dropped, except ESTABLISHED/RELATED return
// traffic in the reply direction. Unlike the user deny set — which drops only
// non-TCP traffic and leaves TCP to the egress proxy — this drops ALL
// protocols and allows NO guest-initiated destination, so a sandbox isolated
// this way cannot reach the network at all, including the orchestrator's own
// in-sandbox IP (which also fronts the NFS proxy, portmapper and hyperloop).
// The orchestrator still drives the resume because it connects INTO the guest
// (envd /init, health probes); connections the guest, or a previous tenant of
// the slot, opened stay dropped. It backs the throwaway
// pause-resume prefetch harvest sandbox, whose envd init must not egress — the
// throwaway is also resumed with its volume mounts suppressed so /init does not
// attempt the (now-blocked) NFS mount.
//
// Like ApplyRules the chain is rebuilt from scratch and committed in a single
// flush; on failure the conn is reset so a poisoned batch cannot leak into a
// later flush.
func (fw *Firewall) DenyEgress(ctx context.Context) (err error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if err = fw.waitPendingClose(ctx); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, fw.resetConn(ctx))
		}
	}()
	defer fw.lastingConnForFlush()()

	fw.conn.FlushChain(fw.filterChain)

	// Rule 1: ESTABLISHED/RELATED in the reply direction → accept (lets the
	// control path, which connects into the guest, get its replies back).
	fw.addEstablishedAcceptRule(true)
	// Rule 2: everything else from the tap → drop, all protocols. No
	// guest-initiated egress is allowed, not even to the orchestrator IP.
	fw.addTapDropRule()

	if err := fw.conn.Flush(); err != nil {
		return fmt.Errorf("flush deny-egress rules: %w", err)
	}

	return nil
}

var maxIPv4 = netip.MustParseAddr("255.255.255.255")

// clearAndReplaceCIDRs clears a set and repopulates it with the given CIDRs.
// Buffered — nothing commits until conn.Flush() in ReplaceUserRules.
func clearAndReplaceCIDRs(conn *nftables.Conn, s set.Set, cidrs []string) error {
	toolkitCIDRs, boundaryStart := splitEgressCIDRs(cidrs)

	if len(toolkitCIDRs) == 0 {
		conn.FlushSet(s.Set())
	} else {
		data, err := set.AddressStringsToSetData(toolkitCIDRs)
		if err != nil {
			return err
		}

		if err := s.ClearAndAddElements(conn, data); err != nil {
			return err
		}
	}

	if !boundaryStart.IsValid() {
		return nil
	}

	// A lone start element (no interval end) runs to the top — nft's own encoding;
	// an explicit 255.255.255.255 end is exclusive and would drop the broadcast.
	if err := conn.SetAddElements(s.Set(), []nftables.SetElement{
		{Key: boundaryStart.AsSlice()},
	}); err != nil {
		return fmt.Errorf("add max-boundary CIDR element: %w", err)
	}

	return nil
}

// splitEgressCIDRs separates toolkit-encodable CIDRs from max-ending ranges (the
// toolkit's end.Next() overflows there). Those collapse to one [boundaryStart,
// maxIPv4] interval; ordinary CIDRs it subsumes are dropped, since the non-merge
// set silently corrupts overlapping elements in a single flush.
func splitEgressCIDRs(cidrs []string) (toolkit []string, boundaryStart netip.Addr) {
	toolkit = make([]string, 0, len(cidrs))
	for _, cidr := range cidrs {
		start, end, ok := ipv4Range(cidr)
		if ok && end == maxIPv4 {
			if !boundaryStart.IsValid() || start.Less(boundaryStart) {
				boundaryStart = start
			}

			continue
		}

		toolkit = append(toolkit, cidr)
	}

	if !boundaryStart.IsValid() {
		return toolkit, boundaryStart
	}

	kept := toolkit[:0]
	for _, cidr := range toolkit {
		if start, _, ok := ipv4Range(cidr); ok && !start.Less(boundaryStart) {
			continue
		}
		kept = append(kept, cidr)
	}

	return kept, boundaryStart
}

// ipv4Range returns the [start, end] of an IPv4 CIDR or bare address; ok is
// false for non-IPv4 or unparseable input.
func ipv4Range(cidr string) (start, end netip.Addr, ok bool) {
	if p, err := netip.ParsePrefix(cidr); err == nil {
		if !p.Addr().Is4() {
			return netip.Addr{}, netip.Addr{}, false
		}
		start, end = extnetip.Range(p.Masked())

		return start, end, true
	}
	if a, err := netip.ParseAddr(cidr); err == nil && a.Is4() {
		return a, a, true
	}

	return netip.Addr{}, netip.Addr{}, false
}
