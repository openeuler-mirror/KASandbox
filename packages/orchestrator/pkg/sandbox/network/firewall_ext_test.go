//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// fwSwitches are the firewall socket switches a test runs with.
type fwSwitches struct {
	perOp, async, keeperClose, sticky, gate bool
}

// setFWSwitches sets the firewall socket switches for one test. Tests that
// call it must not run in parallel.
func setFWSwitches(t *testing.T, s fwSwitches) {
	t.Helper()

	saved := fwSwitches{fwPerOpConn, fwAsyncClose, fwKeeperClose, fwStickyConn, fwCloseGate}
	fwPerOpConn, fwAsyncClose, fwKeeperClose, fwStickyConn, fwCloseGate = s.perOp, s.async, s.keeperClose, s.sticky, s.gate
	t.Cleanup(func() {
		fwPerOpConn, fwAsyncClose, fwKeeperClose, fwStickyConn, fwCloseGate = saved.perOp, saved.async, saved.keeperClose, saved.sticky, saved.gate
	})
}

// fakeNftConns replaces newNftConn for one test. Every connection talks to a
// test dial that acknowledges each message and is numbered in the order it
// was opened; with fail set, every commit fails.
type fakeNftConns struct {
	mu      sync.Mutex
	conns   []*nftables.Conn
	msgs    []int
	deletes []int
	cts     []int
	ctData  []byte
	fail    bool
}

func useFakeNftConns(t *testing.T) *fakeNftConns {
	t.Helper()

	f := &fakeNftConns{}
	saved := newNftConn
	newNftConn = func(opts ...nftables.ConnOption) (*nftables.Conn, error) {
		f.mu.Lock()
		n := len(f.msgs)
		f.msgs = append(f.msgs, 0)
		f.deletes = append(f.deletes, 0)
		f.cts = append(f.cts, 0)
		f.conns = append(f.conns, nil)
		f.mu.Unlock()

		dial := nftables.WithTestDial(func(req []netlink.Message) ([]netlink.Message, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.msgs[n] += len(req)
			for _, msg := range req {
				if msg.Header.Type == netlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8|unix.NFT_MSG_DELTABLE) {
					f.deletes[n]++
				}
				if msg.Header.Type == netlink.HeaderType(unix.NFNL_SUBSYS_CTNETLINK<<8|ipctnlMsgCtDelete) {
					f.cts[n]++
					f.ctData = append([]byte(nil), msg.Data...)
				}
			}
			if f.fail && len(req) > 0 {
				return nil, errors.New("commit refused")
			}

			return req, nil
		})
		conn, err := nftables.New(append(opts, dial)...)

		f.mu.Lock()
		f.conns[n] = conn
		f.mu.Unlock()

		return conn, err
	}
	t.Cleanup(func() { newNftConn = saved })

	return f
}

func (f *fakeNftConns) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.conns)
}

func (f *fakeNftConns) conn(n int) *nftables.Conn {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.conns[n]
}

func (f *fakeNftConns) sent(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.msgs[n]
}

func (f *fakeNftConns) deleted(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.deletes[n]
}

// ctFlushed returns the conntrack flush requests sent on connection n.
func (f *fakeNftConns) ctFlushed(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cts[n]
}

// ctRequest returns the payload of the last conntrack flush request.
func (f *fakeNftConns) ctRequest() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.ctData
}

func (f *fakeNftConns) setFail(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.fail = fail
}

func newFakeFirewall(t *testing.T) *Firewall {
	t.Helper()

	fw, err := NewFirewall(tapInterfaceName, "192.0.2.1", nil, nil, false)
	require.NoError(t, err)

	return fw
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

// With E2B_FW_STICKY_CONN a new slot holds no sticky conn: the table is
// created through the transient one. The first rule change opens the sticky
// conn, every later commit goes through it, and the table delete releases it.
// The slot namespace path is a regular file, so the delete must not try to
// enter it.
func TestStickyConn_KeptFromFirstRuleChangeToTableDelete(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true})
	f := useFakeNftConns(t)

	fw := newFakeFirewall(t)
	require.Equal(t, 1, f.opened())
	assert.Same(t, f.conn(0), fw.conn)
	assert.Nil(t, fw.sticky, "a new slot holds a sticky conn")
	created := f.sent(0)
	assert.Positive(t, created, "the table was not created through the transient conn")

	require.NoError(t, fw.ApplyRules(t.Context(), false, []string{"8.8.8.8/32"}, []string{"0.0.0.0/0"}))
	// 1 is the sticky conn the first rule change opened.
	require.Equal(t, 2, f.opened())
	assert.Same(t, f.conn(1), fw.sticky)
	assert.NotNil(t, fw.stickyNL)
	before := f.sent(1)
	assert.Positive(t, before)

	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	assert.Equal(t, 2, f.opened(), "an operation opened a conn of its own")
	assert.Greater(t, f.sent(1), before)
	assert.Equal(t, created, f.sent(0))
	assert.Same(t, f.conn(0), fw.conn, "the transient conn was not swapped back")
	assert.Same(t, f.conn(1), fw.sticky)
	assert.Nil(t, fw.pendingClose)

	notNS := filepath.Join(t.TempDir(), "cni-1234")
	require.NoError(t, os.WriteFile(notNS, nil, 0o600))
	slot := &Slot{ExternalNetNS: true, NetNSPath: notNS, Firewall: fw}
	require.NoError(t, slot.CloseFirewall())
	assert.Nil(t, slot.Firewall)
	assert.Equal(t, 1, f.deleted(1))
	assert.Nil(t, fw.sticky)
	assert.Nil(t, fw.stickyNL)
	assert.Equal(t, 2, f.opened())
}

// A slot handed to a tenant without rules releases its sticky conn; the next
// commit opens a new one, which then stays. A deny-egress throwaway that falls
// back to an ordinary slot keeps it, as it commits right away.
func TestStickyConn_ReleasedForATenantWithoutRules(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true, gate: true})
	f := useFakeNftConns(t)

	pool := newDeniedTestPool(&fakeStorage{}, 1)

	// The last tenant had rules, so the slot holds its sticky conn (1).
	slot := newTestSlot(1)
	slot.Firewall = newFakeFirewall(t)
	require.NoError(t, slot.Firewall.ApplyRules(t.Context(), false, []string{"8.8.8.8/32"}, nil))
	require.NotNil(t, slot.Firewall.sticky)
	pool.reusedSlots <- slot

	got, err := pool.Get(t.Context(), nil, EgressClassSandbox)
	require.NoError(t, err)
	require.Same(t, slot, got)
	assert.Nil(t, slot.Firewall.sticky)
	require.NotNil(t, slot.Firewall.pendingClose, "the release was not recorded for the close gate")
	requireClosedSoon(t, slot.Firewall.pendingClose, "release without the keeper")

	require.NoError(t, slot.Firewall.ApplyRules(t.Context(), false, []string{"8.8.8.8/32"}, nil))
	require.Equal(t, 3, f.opened())
	assert.Same(t, f.conn(2), slot.Firewall.sticky)
	assert.Positive(t, f.sent(2))
	assert.Nil(t, slot.Firewall.pendingClose, "the commit did not consume the finished release")

	throwaway := newTestSlot(2)
	throwaway.Firewall = newFakeFirewall(t)
	require.NoError(t, throwaway.Firewall.DenyEgress(t.Context()))
	sticky := throwaway.Firewall.sticky
	require.NotNil(t, sticky)
	pool.reusedSlots <- throwaway

	got, err = pool.GetDenied(t.Context(), EgressClassSandbox)
	require.NoError(t, err)
	require.Same(t, throwaway, got)
	assert.Same(t, sticky, throwaway.Firewall.sticky)
	assert.Nil(t, throwaway.Firewall.pendingClose)
}

// A failed commit may leave its batch or a serialization error in the sticky
// conn, so the reset releases it with the transient conn.
func TestStickyConn_ReleasedWhenACommitFails(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true})
	f := useFakeNftConns(t)

	fw := newFakeFirewall(t)
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	sticky := fw.sticky
	require.NotNil(t, sticky)

	f.setFail(true)
	require.Error(t, fw.ApplyRules(t.Context(), false, nil, nil))
	assert.Nil(t, fw.sticky)
	assert.NotSame(t, sticky, fw.conn)
	assert.NotSame(t, f.conn(0), fw.conn, "the transient conn was not replaced")

	f.setFail(false)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NotNil(t, fw.sticky)
	assert.NotSame(t, sticky, fw.sticky)
}

// closeConn, for a slot namespace that is gone, releases the sticky conn too.
func TestStickyConn_ReleasedWithTheNamespaceGone(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true})
	useFakeNftConns(t)

	fw := newFakeFirewall(t)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NotNil(t, fw.sticky)
	require.NoError(t, fw.closeConn())
	assert.Nil(t, fw.sticky)
}

// Without E2B_FW_STICKY_CONN, or without E2B_FW_PER_OP_CONN under it, nothing
// is kept: E2B_FW_ASYNC_CLOSE opens a lasting conn per operation as before,
// and without E2B_FW_CLOSE_GATE nothing is recorded.
func TestStickyConn_SwitchesOff(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	t.Run("per-operation conns", func(t *testing.T) {
		setFWSwitches(t, fwSwitches{perOp: true, async: true})
		f := useFakeNftConns(t)

		fw := newFakeFirewall(t)
		require.Equal(t, 1, f.opened())
		assert.Positive(t, f.sent(0), "the table was not created through the transient conn")
		assert.Nil(t, fw.sticky)

		require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
		require.NoError(t, fw.DenyEgress(t.Context()))
		require.Equal(t, 3, f.opened())
		assert.Positive(t, f.sent(1))
		assert.Positive(t, f.sent(2))
		assert.Same(t, f.conn(0), fw.conn)
		assert.Nil(t, fw.sticky)
		assert.Nil(t, fw.pendingClose)

		slot := newTestSlot(1)
		slot.Firewall = fw
		pool := newDeniedTestPool(&fakeStorage{}, 1)
		pool.reusedSlots <- slot
		_, err := pool.Get(t.Context(), nil, EgressClassSandbox)
		require.NoError(t, err)
		assert.Nil(t, fw.pendingClose)
	})

	t.Run("lasting conn per slot", func(t *testing.T) {
		setFWSwitches(t, fwSwitches{sticky: true, gate: true})
		f := useFakeNftConns(t)

		fw := newFakeFirewall(t)
		require.Equal(t, 1, f.opened())
		assert.True(t, fw.lasting)
		assert.Nil(t, fw.sticky)

		require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
		assert.Equal(t, 1, f.opened())
		assert.Nil(t, fw.pendingClose)
	})
}

func TestWaitPendingClose(t *testing.T) { //nolint:paralleltest // sets closeGateMaxWait
	fw := &Firewall{}
	require.NoError(t, fw.waitPendingClose(t.Context()))

	done := make(chan struct{})
	close(done)
	fw.pendingClose = done
	require.NoError(t, fw.waitPendingClose(t.Context()))
	assert.Nil(t, fw.pendingClose)

	pending := make(chan struct{})
	fw.pendingClose = pending
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, fw.waitPendingClose(ctx), context.Canceled)
	assert.NotNil(t, fw.pendingClose, "a wait cut short forgot the pending close")

	saved := closeGateMaxWait
	closeGateMaxWait = 50 * time.Millisecond
	t.Cleanup(func() { closeGateMaxWait = saved })

	start := time.Now()
	require.NoError(t, fw.waitPendingClose(context.Background()))
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.NotNil(t, fw.pendingClose, "a bounded wait forgot the pending close")
}

// ApplyRules sends nothing until the pending close is done; a context that
// ends meanwhile fails it without a commit and without a reset. Close waits
// as long as the bound allows.
func TestCloseGate_CommitsWaitForThePendingClose(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true, gate: true})
	f := useFakeNftConns(t)

	fw := newFakeFirewall(t)
	// Open the sticky conn (1).
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	before := f.sent(1)

	pending := make(chan struct{})
	fw.mu.Lock()
	fw.pendingClose = pending
	fw.mu.Unlock()

	applied := make(chan error, 1)
	go func() { applied <- fw.ApplyRules(context.Background(), false, nil, nil) }()

	select {
	case err := <-applied:
		t.Fatalf("ApplyRules returned before the pending close was done: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	assert.Equal(t, before, f.sent(1), "committed before the pending close was done")

	close(pending)
	select {
	case err := <-applied:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("ApplyRules still waiting after the pending close was done")
	}
	assert.Greater(t, f.sent(1), before)

	sticky := fw.sticky
	before = f.sent(1)
	fw.pendingClose = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, fw.DenyEgress(ctx), context.Canceled)
	assert.Equal(t, before, f.sent(1))
	assert.Same(t, sticky, fw.sticky, "a wait cut short reset the conn")

	saved := closeGateMaxWait
	closeGateMaxWait = 50 * time.Millisecond
	t.Cleanup(func() { closeGateMaxWait = saved })

	start := time.Now()
	require.NoError(t, fw.Close())
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.Equal(t, 1, f.deleted(1))
}

// A tracked release finishes after the previous one; without the gate nothing
// is recorded.
func TestReleaseSticky_RecordsThePendingClose(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true, gate: true})
	useFakeNftConns(t)

	fw := newFakeFirewall(t)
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

	fwCloseGate = false
	fw = newFakeFirewall(t)
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	require.NotNil(t, fw.sticky)
	fw.releaseSticky()
	assert.Nil(t, fw.sticky)
	assert.Nil(t, fw.pendingClose)
}

// socketInode returns the inode of the socket fd refers to.
func socketInode(t *testing.T, fd int) uint64 {
	t.Helper()

	var st unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &st))
	require.Equal(t, uint32(unix.S_IFSOCK), st.Mode&unix.S_IFMT, "not a socket")

	return st.Ino
}

// socketCopies counts the descriptors of this process that refer to the
// socket with inode ino.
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

// installFakeKeeper makes keeperCloseActive true with a keeper served by this
// test: it receives one "R" request with room for exactly maxFDs descriptors,
// replies "OK", hands the descriptors to the test and closes them in order
// once release is closed. With maxFDs 0 it is a keeper from before "R": it
// reads the request without a control buffer, so the kernel drops the
// descriptors, and replies an error.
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

// newRealStickyConn opens a sticky conn on a real netfilter netlink socket,
// which needs no privileges as long as nothing is committed through it.
func newRealStickyConn(t *testing.T) (*nftables.Conn, *netlink.Conn, uint64) {
	t.Helper()

	conn, nl, err := newStickyConn()
	if err != nil {
		t.Skipf("cannot open a netfilter netlink socket: %v", err)
	}
	rc, err := nl.SyscallConn()
	require.NoError(t, err)
	var ino uint64
	require.NoError(t, rc.Control(func(fd uintptr) { ino = socketInode(t, int(fd)) }))

	return conn, nl, ino
}

// Through the keeper, the gate opens only after the keeper has closed its copy
// of the socket: the keeper gets the socket, duplicated at release time, and
// the pipe write end in one message, and closes them in that order.
func TestCloseGate_WaitsForTheKeeperToCloseTheSocket(t *testing.T) { //nolint:paralleltest // sets package switches and the keeper
	setFWSwitches(t, fwSwitches{perOp: true, keeperClose: true, sticky: true, gate: true})
	closeKeeper := make(chan struct{})
	received := installFakeKeeper(t, maxPassedFDsForTest, closeKeeper)

	conn, nl, ino := newRealStickyConn(t)
	require.Equal(t, 1, socketCopies(t, ino))

	done := releaseStickyConn(conn, nl, true, nil)
	require.NotNil(t, done)

	fds := <-received
	require.Len(t, fds, 2)
	assert.Equal(t, ino, socketInode(t, fds[0]))
	var st unix.Stat_t
	require.NoError(t, unix.Fstat(fds[1], &st))
	assert.Equal(t, uint32(unix.S_IFIFO), st.Mode&unix.S_IFMT, "the second descriptor is not the pipe")

	// The orchestrator's copy is closed right away; the keeper's stays.
	require.Eventually(t, func() bool { return socketCopies(t, ino) == 1 }, 2*time.Second, 10*time.Millisecond)
	requireStillOpen(t, done, "gate with the keeper still holding the socket")

	close(closeKeeper)
	requireClosedSoon(t, done, "gate after the keeper closed the socket")
	assert.Zero(t, socketCopies(t, ino))
}

// maxPassedFDsForTest mirrors maxPassedFDs of fc-netns-exec's tap keeper,
// which has been 8 since the keeper took "R" requests.
const maxPassedFDsForTest = 8

// A keeper from before "R" refuses the request, and the kernel drops the
// descriptors it did not receive; the orchestrator's own close is then the
// last one, and the gate opens once it has returned.
func TestCloseGate_KeeperWithoutRelease(t *testing.T) { //nolint:paralleltest // sets package switches and the keeper
	setFWSwitches(t, fwSwitches{perOp: true, keeperClose: true, sticky: true, gate: true})
	received := installFakeKeeper(t, 0, nil)

	conn, nl, ino := newRealStickyConn(t)
	done := releaseStickyConn(conn, nl, true, nil)
	require.NotNil(t, done)

	assert.Nil(t, <-received)
	requireClosedSoon(t, done, "gate with a keeper that refuses the socket")
	assert.Zero(t, socketCopies(t, ino))
}

// A keeper with room for one descriptor only would get the socket alone; the
// kernel drops the pipe write end, and the gate opens once the orchestrator's
// own close has returned instead of hanging. Every keeper that takes "R"
// requests has room for 8.
func TestCloseGate_DoesNotHangOnAKeeperThatTakesOneDescriptor(t *testing.T) { //nolint:paralleltest // sets package switches and the keeper
	setFWSwitches(t, fwSwitches{perOp: true, async: true, keeperClose: true, gate: true})
	closeKeeper := make(chan struct{})
	received := installFakeKeeper(t, 1, closeKeeper)
	defer close(closeKeeper)

	_, release, err := newLastingConn()
	if err != nil {
		t.Skipf("cannot open a netfilter netlink socket: %v", err)
	}

	done := release(true, nil)
	require.NotNil(t, done)

	fds := <-received
	require.Len(t, fds, 1)
	ino := socketInode(t, fds[0])

	requireClosedSoon(t, done, "gate with a one-descriptor keeper")
	assert.Equal(t, 1, socketCopies(t, ino), "only the keeper's copy should be left")
}

// Without the keeper the gate opens once the background close has returned.
func TestCloseGate_WithoutTheKeeper(t *testing.T) { //nolint:paralleltest // sets package switches
	setFWSwitches(t, fwSwitches{perOp: true, keeperClose: true, sticky: true, gate: true})
	saved := keeper.Load()
	keeper.Store(nil)
	t.Cleanup(func() { keeper.Store(saved) })

	conn, nl, ino := newRealStickyConn(t)
	done := releaseStickyConn(conn, nl, true, nil)
	require.NotNil(t, done)
	requireClosedSoon(t, done, "gate without the keeper")
	assert.Zero(t, socketCopies(t, ino))

	// Untracked, nothing is recorded, and the socket is still closed.
	conn, nl, ino = newRealStickyConn(t)
	assert.Nil(t, releaseStickyConn(conn, nl, false, nil))
	require.Eventually(t, func() bool { return socketCopies(t, ino) == 0 }, 2*time.Second, 10*time.Millisecond)
}

// setStickyCtFlush sets E2B_FW_STICKY_CT_FLUSH for one test. Tests that call it
// must not run in parallel.
func setStickyCtFlush(t *testing.T, on bool) {
	t.Helper()

	saved := fwStickyCtFlush
	fwStickyCtFlush = on
	t.Cleanup(func() { fwStickyCtFlush = saved })
}

// With E2B_FW_STICKY_CT_FLUSH the conntrack flush of a deny-egress throwaway
// goes through the sticky conn its deny-egress chain opened: no conn is opened
// for it, the sticky conn stays, and the request is the one
// netlink.ConntrackTableFlush sends.
func TestStickyCtFlush_ThroughTheStickyConn(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true, gate: true})
	setStickyCtFlush(t, true)
	f := useFakeNftConns(t)

	fw := newFakeFirewall(t)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.Equal(t, 2, f.opened())
	sticky := fw.sticky
	require.Same(t, f.conn(1), sticky)

	assert.True(t, fw.flushConntrack(t.Context()))
	assert.Equal(t, 2, f.opened(), "the flush opened a conn of its own")
	assert.Equal(t, 1, f.ctFlushed(1))
	assert.Zero(t, f.ctFlushed(0))
	assert.Equal(t, []byte{unix.AF_INET, unix.NFNETLINK_V0, 0, 0}, f.ctRequest())
	assert.Same(t, sticky, fw.sticky)
	assert.Nil(t, fw.pendingClose)

	// The next commit still goes through the same conn.
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	assert.Equal(t, 2, f.opened())
	assert.Same(t, sticky, fw.sticky)
}

// A slot that holds no sticky conn opens one for the flush and keeps it, as a
// rule change does.
func TestStickyCtFlush_OpensTheStickyConn(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true})
	setStickyCtFlush(t, true)
	f := useFakeNftConns(t)

	fw := newFakeFirewall(t)
	require.Nil(t, fw.sticky)

	assert.True(t, fw.flushConntrack(t.Context()))
	require.Equal(t, 2, f.opened())
	assert.Same(t, f.conn(1), fw.sticky)
	assert.Equal(t, 1, f.ctFlushed(1))
}

// A failed request releases the sticky conn, recorded for the close gate, and
// leaves the flush to the caller's own socket.
func TestStickyCtFlush_FailureLeavesItToTheCaller(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true, gate: true})
	setStickyCtFlush(t, true)
	f := useFakeNftConns(t)

	fw := newFakeFirewall(t)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NotNil(t, fw.sticky)

	f.setFail(true)
	assert.False(t, fw.flushConntrack(t.Context()))
	assert.Nil(t, fw.sticky)
	require.NotNil(t, fw.pendingClose, "the release was not recorded for the close gate")
	requireClosedSoon(t, fw.pendingClose, "release of the failed sticky conn")
}

// Without the switch, or without the sticky conns it rides on, nothing is sent
// and no conn is opened.
func TestStickyCtFlush_SwitchesOff(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	for _, tc := range []struct {
		name string
		sw   fwSwitches
		on   bool
	}{
		{"switch off", fwSwitches{perOp: true, sticky: true}, false},
		{"no sticky conns", fwSwitches{perOp: true}, true},
		{"no per-operation conns", fwSwitches{sticky: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setFWSwitches(t, tc.sw)
			setStickyCtFlush(t, tc.on)
			f := useFakeNftConns(t)

			fw := newFakeFirewall(t)
			opened := f.opened()

			assert.False(t, fw.flushConntrack(t.Context()))
			assert.Equal(t, opened, f.opened())
			for i := range opened {
				assert.Zero(t, f.ctFlushed(i))
			}
			assert.Nil(t, fw.sticky)
		})
	}
}
