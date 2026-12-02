//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type fwSwitches struct {
	perOp, keeperClose, sticky, gate, ctFlush bool
}

// setFWSwitches sets the firewall socket switches for one test, which must not run in parallel.
func setFWSwitches(t *testing.T, s fwSwitches) {
	t.Helper()
	set := func(s fwSwitches) {
		fwPerOpConn, fwKeeperClose, fwStickyConn, fwCloseGate, fwStickyCtFlush = s.perOp, s.keeperClose, s.sticky, s.gate, s.ctFlush
	}
	saved := fwSwitches{fwPerOpConn, fwKeeperClose, fwStickyConn, fwCloseGate, fwStickyCtFlush}
	set(s)
	t.Cleanup(func() { set(saved) })
}

// fakeConn is what the fake behind one opened conn has seen.
type fakeConn struct {
	conn                     *nftables.Conn
	sent, deleted, ctFlushes int
	ctData                   []byte
}

// fakeNftConns dials fakes that acknowledge each message, in the order opened; with fail set, commits fail.
type fakeNftConns struct {
	mu    sync.Mutex
	conns []*fakeConn
	fail  atomic.Bool
}

// fakeFirewall sets the switches and returns a firewall built through fake conns, the first of which is conn 0.
func fakeFirewall(t *testing.T, sw fwSwitches) (*fakeNftConns, *Firewall) {
	t.Helper()
	setFWSwitches(t, sw)
	f := &fakeNftConns{}
	saved := newNftConn
	newNftConn = func(opts ...nftables.ConnOption) (*nftables.Conn, error) {
		c := &fakeConn{}
		dial := nftables.WithTestDial(func(req []netlink.Message) ([]netlink.Message, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			c.sent += len(req)
			for _, msg := range req {
				switch msg.Header.Type {
				case netlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8 | unix.NFT_MSG_DELTABLE):
					c.deleted++
				case netlink.HeaderType(unix.NFNL_SUBSYS_CTNETLINK<<8 | ipctnlMsgCtDelete):
					c.ctFlushes++
					c.ctData = append([]byte(nil), msg.Data...)
				}
			}
			if f.fail.Load() && len(req) > 0 {
				return nil, errors.New("commit refused")
			}

			return req, nil
		})
		conn, err := nftables.New(append(opts, dial)...)
		f.mu.Lock()
		c.conn = conn
		f.conns = append(f.conns, c)
		f.mu.Unlock()

		return conn, err
	}
	t.Cleanup(func() { newNftConn = saved })
	fw, err := NewFirewall(tapInterfaceName, "192.0.2.1", nil, nil, false)
	require.NoError(t, err)

	return f, fw
}

func (f *fakeNftConns) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.conns)
}

// at returns what the n-th conn opened has seen so far.
func (f *fakeNftConns) at(n int) fakeConn {
	f.mu.Lock()
	defer f.mu.Unlock()

	return *f.conns[n]
}

func requireClosedSoon(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: not closed", what)
	}
}

func requireStillOpen(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s: closed too early", what)
	case <-time.After(100 * time.Millisecond):
	}
}

// The slot namespace path is a regular file, so the delete must not try to enter it.
func TestStickyConn_KeptFromFirstRuleChangeToTableDelete(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	f, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true})
	assert.False(t, fw.flushConntrack(t.Context()), "the conntrack flush switch is off")
	require.Equal(t, 1, f.opened())
	assert.Same(t, f.at(0).conn, fw.conn)
	assert.Nil(t, fw.sticky, "a new slot holds a sticky conn")
	created := f.at(0).sent
	assert.Positive(t, created, "the table was not created through the transient conn")
	require.NoError(t, fw.ApplyRules(t.Context(), false, []string{"8.8.8.8/32"}, []string{"0.0.0.0/0"}))
	// 1 is the sticky conn the first rule change opened.
	require.Equal(t, 2, f.opened())
	assert.Same(t, f.at(1).conn, fw.sticky)
	assert.NotNil(t, fw.stickyNL)
	before := f.at(1).sent
	assert.Positive(t, before)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	assert.Equal(t, 2, f.opened(), "an operation opened a conn of its own")
	assert.Greater(t, f.at(1).sent, before)
	assert.Equal(t, created, f.at(0).sent)
	assert.Same(t, f.at(0).conn, fw.conn, "the transient conn was not swapped back")
	assert.Same(t, f.at(1).conn, fw.sticky)
	assert.Nil(t, fw.pendingClose)
	notNS := filepath.Join(t.TempDir(), "cni-1234")
	require.NoError(t, os.WriteFile(notNS, nil, 0o600))
	slot := &Slot{ExternalNetNS: true, NetNSPath: notNS, Firewall: fw}
	require.NoError(t, slot.CloseFirewall())
	assert.Nil(t, slot.Firewall)
	assert.Equal(t, 1, f.at(1).deleted)
	assert.Nil(t, fw.sticky)
	assert.Nil(t, fw.stickyNL)
	assert.Equal(t, 2, f.opened())
}

func TestStickyConn_ReleasedForATenantWithoutRules(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	f, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true, gate: true})
	pool := NewPool(2, 4, &fakeStorage{}, Config{IsolateNetNSDir: "false"})
	// The last tenant had rules, so the slot holds its sticky conn (1).
	slot := newTestSlot(1)
	slot.Firewall = fw
	require.NoError(t, fw.ApplyRules(t.Context(), false, []string{"8.8.8.8/32"}, nil))
	require.NotNil(t, fw.sticky)
	pool.reusedSlots <- slot
	got, err := pool.Get(t.Context(), nil, EgressClassSandbox)
	require.NoError(t, err)
	require.Same(t, slot, got)
	assert.Nil(t, fw.sticky)
	require.NotNil(t, fw.pendingClose, "the release was not recorded for the close gate")
	requireClosedSoon(t, fw.pendingClose, "release without the keeper")
	require.NoError(t, fw.ApplyRules(t.Context(), false, []string{"8.8.8.8/32"}, nil))
	require.Equal(t, 3, f.opened())
	assert.Same(t, f.at(2).conn, fw.sticky)
	assert.Positive(t, f.at(2).sent)
	assert.Nil(t, fw.pendingClose, "the commit did not consume the finished release")
}

// Without the close gate a release is not recorded; with the namespace gone, closeConn releases the sticky conn too.
func TestStickyConn_ReleasedWhenACommitFails(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	f, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true})
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	sticky := fw.sticky
	require.NotNil(t, sticky)
	f.fail.Store(true)
	require.Error(t, fw.ApplyRules(t.Context(), false, nil, nil))
	assert.Nil(t, fw.sticky)
	assert.Nil(t, fw.pendingClose)
	assert.NotSame(t, sticky, fw.conn)
	assert.NotSame(t, f.at(0).conn, fw.conn, "the transient conn was not replaced")
	f.fail.Store(false)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NotNil(t, fw.sticky)
	assert.NotSame(t, sticky, fw.sticky)
	require.NoError(t, fw.closeConn())
	assert.Nil(t, fw.sticky)
}

func TestStickyConn_SwitchesOff(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	t.Run("per-operation conns", func(t *testing.T) {
		f, fw := fakeFirewall(t, fwSwitches{perOp: true, ctFlush: true})
		require.Equal(t, 1, f.opened())
		created := f.at(0).sent
		assert.Positive(t, created, "the table was not created through the transient conn")
		require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
		require.NoError(t, fw.DenyEgress(t.Context()))
		assert.False(t, fw.flushConntrack(t.Context()), "a conntrack flush without sticky conns")
		assert.Equal(t, 1, f.opened(), "an operation opened a conn of its own")
		assert.Greater(t, f.at(0).sent, created)
		assert.Same(t, f.at(0).conn, fw.conn)
		assert.Nil(t, fw.sticky)
		slot := newTestSlot(1)
		slot.Firewall = fw
		pool := NewPool(2, 4, &fakeStorage{}, Config{IsolateNetNSDir: "false"})
		pool.reusedSlots <- slot
		_, err := pool.Get(t.Context(), nil, EgressClassSandbox)
		require.NoError(t, err)
		assert.Nil(t, fw.pendingClose)
		// A namespace that is gone took the table with it, so nothing is sent; the path is a temporary one, since a
		// real ns-<idx> could be the namespace of a live slot.
		sent := f.at(0).sent
		slot.ExternalNetNS, slot.NetNSPath = true, filepath.Join(t.TempDir(), "cni-gone")
		require.NoError(t, slot.CloseFirewall())
		assert.Nil(t, slot.Firewall)
		assert.Equal(t, sent, f.at(0).sent)
		assert.Equal(t, 1, f.opened())
	})
	t.Run("lasting conn per slot", func(t *testing.T) {
		f, fw := fakeFirewall(t, fwSwitches{sticky: true, gate: true, ctFlush: true})
		assert.True(t, fw.lasting)
		require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
		assert.False(t, fw.flushConntrack(t.Context()), "a conntrack flush without per-operation conns")
		assert.Equal(t, 1, f.opened())
		assert.Nil(t, fw.sticky)
		assert.Nil(t, fw.pendingClose)
		// The namespace path is a regular file, so entering it would fail with "not a namespace".
		notNS := filepath.Join(t.TempDir(), "cni-1234")
		require.NoError(t, os.WriteFile(notNS, nil, 0o600))
		slot := &Slot{ExternalNetNS: true, NetNSPath: notNS, Firewall: fw}
		require.NoError(t, slot.CloseFirewall())
		assert.Nil(t, slot.Firewall)
		assert.Equal(t, 1, f.at(0).deleted)
	})
}

func TestCloseGate_CommitsWaitForThePendingClose(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	f, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true, gate: true})
	// Open the sticky conn (1).
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	before := f.at(1).sent
	pending := make(chan struct{})
	fw.pendingClose = pending
	applied := make(chan error, 1)
	go func() { applied <- fw.ApplyRules(context.Background(), false, nil, nil) }()
	require.Never(t, func() bool { return len(applied) > 0 }, 100*time.Millisecond, 10*time.Millisecond,
		"ApplyRules returned before the pending close was done")
	assert.Equal(t, before, f.at(1).sent, "committed before the pending close was done")
	close(pending)
	require.Eventually(t, func() bool { return len(applied) > 0 }, 2*time.Second, 10*time.Millisecond,
		"ApplyRules still waiting after the pending close was done")
	require.NoError(t, <-applied)
	assert.Greater(t, f.at(1).sent, before)
	sticky := fw.sticky
	before = f.at(1).sent
	fw.pendingClose = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, fw.DenyEgress(ctx), context.Canceled)
	assert.Equal(t, before, f.at(1).sent)
	assert.Same(t, sticky, fw.sticky, "a wait cut short reset the conn")
	assert.NotNil(t, fw.pendingClose, "a wait cut short forgot the pending close")
	saved := closeGateMaxWait
	closeGateMaxWait = 50 * time.Millisecond
	t.Cleanup(func() { closeGateMaxWait = saved })
	start := time.Now()
	require.NoError(t, fw.Close())
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.Equal(t, 1, f.at(1).deleted)
	assert.NotNil(t, fw.pendingClose, "a bounded wait forgot the pending close")
}

func TestReleaseSticky_RecordsThePendingClose(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	_, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true, gate: true})
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	require.NotNil(t, fw.sticky)
	prev := make(chan struct{})
	fw.pendingClose = prev
	fw.releaseSticky()
	require.NotNil(t, fw.pendingClose)
	assert.NotEqual(t, (<-chan struct{})(prev), fw.pendingClose, "the release was not recorded")
	requireStillOpen(t, fw.pendingClose, "release chained to an unfinished one")
	close(prev)
	requireClosedSoon(t, fw.pendingClose, "release chained to a finished one")
}

func socketInode(t *testing.T, fd int) uint64 {
	t.Helper()
	var st unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &st))
	require.Equal(t, uint32(unix.S_IFSOCK), st.Mode&unix.S_IFMT, "not a socket")

	return st.Ino
}

func socketCopies(t *testing.T, ino uint64) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	want := fmt.Sprintf("socket:[%d]", ino)
	n := 0
	for _, e := range entries {
		if link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && link == want {
			n++
		}
	}

	return n
}

// installFakeKeeper installs a keeper served by the test that takes one "R" request with room for maxFDs descriptors,
// replies "OK", sends them to the returned channel and closes them in order once release is closed. With maxFDs 0 it
// is a keeper from before "R", which reads without a control buffer, so the kernel drops the descriptors, and fails.
func installFakeKeeper(t *testing.T, maxFDs int, release <-chan struct{}) <-chan []int {
	t.Helper()
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	k := &tapKeeper{conn: os.NewFile(uintptr(sp[0]), "tap-keeper")}
	k.alive.Store(true)
	saved := keeper.Load()
	keeper.Store(k)
	received := make(chan []int, 1)
	stop := make(chan struct{})
	served := make(chan struct{})
	go func() {
		defer close(served)
		buf := make([]byte, 16)
		if maxFDs == 0 {
			_, err := unix.Read(sp[1], buf)
			received <- nil
			if err == nil {
				_, _ = unix.Write(sp[1], []byte("ERR malformed request"))
			}

			return
		}
		// CmsgSpace would round the room up to two descriptors.
		oob := make([]byte, unix.CmsgLen(4*maxFDs))
		n, oobn, _, _, err := unix.Recvmsg(sp[1], buf, oob, unix.MSG_CMSG_CLOEXEC)
		if err != nil || string(buf[:n]) != "R" {
			received <- nil

			return
		}
		var fds []int
		if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for i := range msgs {
				if rights, err := unix.ParseUnixRights(&msgs[i]); err == nil {
					fds = append(fds, rights...)
				}
			}
		}
		received <- fds
		_, _ = unix.Write(sp[1], []byte("OK"))
		select {
		case <-release:
		case <-stop:
		}
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()
	// Closing the orchestrator end ends a receive still waiting.
	t.Cleanup(func() {
		keeper.Store(saved)
		close(stop)
		k.conn.Close()
		<-served
		unix.Close(sp[1])
	})

	return received
}

// newRealStickyConn opens a sticky conn on a real netfilter socket, which needs no privileges until a commit.
func newRealStickyConn(t *testing.T) (*nftables.Conn, *netlink.Conn, uint64) {
	t.Helper()
	conn, nl, err := newLastingConn("sticky")
	if err != nil {
		t.Skipf("cannot open a netfilter netlink socket: %v", err)
	}
	rc, err := nl.SyscallConn()
	require.NoError(t, err)
	var ino uint64
	require.NoError(t, rc.Control(func(fd uintptr) { ino = socketInode(t, int(fd)) }))

	return conn, nl, ino
}

// maxPassedFDsForTest mirrors maxPassedFDs of fc-netns-exec's tap keeper.
const maxPassedFDsForTest = 8

func TestCloseGate_WaitsForTheKeeperToCloseTheSocket(t *testing.T) { //nolint:paralleltest // sets package switches and the keeper
	setFWSwitches(t, fwSwitches{perOp: true, keeperClose: true, sticky: true, gate: true})
	closeKeeper := make(chan struct{})
	received := installFakeKeeper(t, maxPassedFDsForTest, closeKeeper)
	conn, nl, ino := newRealStickyConn(t)
	require.Equal(t, 1, socketCopies(t, ino))
	done := releaseLasting(conn, nl, true, nil)
	require.NotNil(t, done)
	fds := <-received
	require.Len(t, fds, 2)
	assert.Equal(t, ino, socketInode(t, fds[0]))
	var st unix.Stat_t
	require.NoError(t, unix.Fstat(fds[1], &st))
	assert.Equal(t, uint32(unix.S_IFIFO), st.Mode&unix.S_IFMT, "the second descriptor is not the pipe")
	require.Eventually(t, func() bool { return socketCopies(t, ino) == 1 }, 2*time.Second, 10*time.Millisecond)
	requireStillOpen(t, done, "gate with the keeper still holding the socket")
	close(closeKeeper)
	requireClosedSoon(t, done, "gate after the keeper closed the socket")
	assert.Zero(t, socketCopies(t, ino))
}

// A keeper from before "R" fails the request, and the kernel drops the descriptors it has no room for.
func TestCloseGate_WithoutAWorkingKeeper(t *testing.T) { //nolint:paralleltest // sets package switches and the keeper
	setFWSwitches(t, fwSwitches{perOp: true, keeperClose: true, sticky: true, gate: true})
	received := installFakeKeeper(t, 0, nil)
	conn, nl, ino := newRealStickyConn(t)
	done := releaseLasting(conn, nl, true, nil)
	require.NotNil(t, done)
	assert.Nil(t, <-received)
	requireClosedSoon(t, done, "gate with a keeper that refuses the socket")
	assert.Zero(t, socketCopies(t, ino))
	keeper.Store(nil) // restored by installFakeKeeper's cleanup
	conn, nl, ino = newRealStickyConn(t)
	done = releaseLasting(conn, nl, true, nil)
	require.NotNil(t, done)
	requireClosedSoon(t, done, "gate without the keeper")
	assert.Zero(t, socketCopies(t, ino))
	conn, nl, ino = newRealStickyConn(t)
	assert.Nil(t, releaseLasting(conn, nl, false, nil))
	require.Eventually(t, func() bool { return socketCopies(t, ino) == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestCloseGate_DoesNotHangOnAKeeperThatTakesOneDescriptor(t *testing.T) { //nolint:paralleltest // sets package switches and the keeper
	setFWSwitches(t, fwSwitches{perOp: true, keeperClose: true, gate: true})
	closeKeeper := make(chan struct{})
	received := installFakeKeeper(t, 1, closeKeeper)
	defer close(closeKeeper)
	conn, nl, ino := newRealStickyConn(t)
	done := releaseLasting(conn, nl, true, nil)
	require.NotNil(t, done)
	require.Len(t, <-received, 1)
	requireClosedSoon(t, done, "gate with a one-descriptor keeper")
	assert.Equal(t, 1, socketCopies(t, ino), "only the keeper's copy should be left")
}

// The flush opens the sticky conn (1) when none is held, and the operations after it use that conn.
func TestStickyCtFlush_ThroughTheStickyConn(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	f, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true, gate: true, ctFlush: true})
	require.Nil(t, fw.sticky)
	assert.True(t, fw.flushConntrack(t.Context()))
	require.Equal(t, 2, f.opened())
	sticky := fw.sticky
	require.Same(t, f.at(1).conn, sticky)
	require.NoError(t, fw.DenyEgress(t.Context()))
	assert.True(t, fw.flushConntrack(t.Context()))
	assert.Equal(t, 2, f.opened(), "an operation opened a conn of its own")
	assert.Equal(t, 2, f.at(1).ctFlushes)
	assert.Zero(t, f.at(0).ctFlushes)
	assert.Equal(t, []byte{unix.AF_INET, unix.NFNETLINK_V0, 0, 0}, f.at(1).ctData)
	assert.Same(t, sticky, fw.sticky)
	assert.Nil(t, fw.pendingClose)
}

func TestStickyCtFlush_FailureLeavesItToTheCaller(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	f, fw := fakeFirewall(t, fwSwitches{perOp: true, sticky: true, gate: true, ctFlush: true})
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NotNil(t, fw.sticky)
	f.fail.Store(true)
	assert.False(t, fw.flushConntrack(t.Context()))
	assert.Nil(t, fw.sticky)
	require.NotNil(t, fw.pendingClose, "the release was not recorded for the close gate")
	requireClosedSoon(t, fw.pendingClose, "release of the failed sticky conn")
}
