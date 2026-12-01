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

type fwSwitches struct {
	perOp, async, keeperClose, sticky, gate bool
}

// setFWSwitches sets the firewall socket switches for one test, which must not run in parallel.
func setFWSwitches(t *testing.T, s fwSwitches) {
	t.Helper()
	saved := fwSwitches{fwPerOpConn, fwAsyncClose, fwKeeperClose, fwStickyConn, fwCloseGate}
	fwPerOpConn, fwAsyncClose, fwKeeperClose, fwStickyConn, fwCloseGate = s.perOp, s.async, s.keeperClose, s.sticky, s.gate
	t.Cleanup(func() {
		fwPerOpConn, fwAsyncClose, fwKeeperClose, fwStickyConn, fwCloseGate = saved.perOp, saved.async, saved.keeperClose, saved.sticky, saved.gate
	})
}

// fakeNftConns dials fakes that acknowledge each message, numbered in the order opened; with fail set, commits fail.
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

func (f *fakeNftConns) ctFlushed(n int) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cts[n]
}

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

// The slot namespace path is a regular file, so the delete must not try to enter it.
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

func TestStickyConn_ReleasedWithTheNamespaceGone(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true, sticky: true})
	useFakeNftConns(t)
	fw := newFakeFirewall(t)
	require.NoError(t, fw.DenyEgress(t.Context()))
	require.NotNil(t, fw.sticky)
	require.NoError(t, fw.closeConn())
	assert.Nil(t, fw.sticky)
}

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
	require.Eventually(t, func() bool { return socketCopies(t, ino) == 1 }, 2*time.Second, 10*time.Millisecond)
	requireStillOpen(t, done, "gate with the keeper still holding the socket")
	close(closeKeeper)
	requireClosedSoon(t, done, "gate after the keeper closed the socket")
	assert.Zero(t, socketCopies(t, ino))
}

// maxPassedFDsForTest mirrors maxPassedFDs of fc-netns-exec's tap keeper.
const maxPassedFDsForTest = 8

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
	conn, nl, ino = newRealStickyConn(t)
	assert.Nil(t, releaseStickyConn(conn, nl, false, nil))
	require.Eventually(t, func() bool { return socketCopies(t, ino) == 0 }, 2*time.Second, 10*time.Millisecond)
}

// setStickyCtFlush sets E2B_FW_STICKY_CT_FLUSH for one test, which must not run in parallel.
func setStickyCtFlush(t *testing.T, on bool) {
	t.Helper()
	saved := fwStickyCtFlush
	fwStickyCtFlush = on
	t.Cleanup(func() { fwStickyCtFlush = saved })
}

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
	require.NoError(t, fw.ApplyRules(t.Context(), false, nil, nil))
	assert.Equal(t, 2, f.opened())
	assert.Same(t, sticky, fw.sticky)
}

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
