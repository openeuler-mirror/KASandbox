//go:build linux

package userfaultfd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/memory"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

type fakeBaseResource struct {
	copies atomic.Int32
	closed atomic.Bool
}

func (f *fakeBaseResource) fd() int { return 42 }
func (f *fakeBaseResource) copyPage(_ int64, _ []byte) error {
	f.copies.Add(1)
	return nil
}
func (f *fakeBaseResource) close() error {
	f.closed.Store(true)
	return nil
}

type fakePageReader struct {
	reads     atomic.Int32
	blockSize int64
	fn        func(p []byte, off int64) (int, error)
}

func (r *fakePageReader) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	r.reads.Add(1)
	return r.fn(p, off)
}

func (r *fakePageReader) BlockSize() int64 {
	return r.blockSize
}

func TestBaseLeaseEnsurePageFastPath(t *testing.T) {
	res := &fakeBaseResource{}
	store := &BaseStore{
		entries: make(map[string]*baseEntry),
		create:  func(int64, int64) (baseResource, error) { return res, nil },
	}

	const pageSize = header.PageSize
	lease1, err := store.Acquire("build-1", 4*pageSize, pageSize)
	require.NoError(t, err)
	lease2, err := store.Acquire("build-1", 4*pageSize, pageSize)
	require.NoError(t, err)

	var failFirst atomic.Bool
	failFirst.Store(true)
	src := &fakePageReader{
		fn: func(p []byte, off int64) (int, error) {
			if off == 2*pageSize && failFirst.Swap(false) {
				return 0, errors.New("transient read error")
			}
			clear(p)
			if off != pageSize {
				p[0] = byte(off/pageSize + 1)
			}
			return len(p), nil
		},
	}

	// Concurrent callers load data page 0 and zero page 1 once each, then hit fast path.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				z, err := lease1.EnsurePage(context.Background(), 0, src)
				assert.NoError(t, err)
				assert.False(t, z)

				z, err = lease2.EnsurePage(context.Background(), pageSize, src)
				assert.NoError(t, err)
				assert.True(t, z)
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(2), src.reads.Load())
	assert.Equal(t, int32(1), res.copies.Load(), "zero page should not be copied into memfd")

	// Failed fill is not cached; retry succeeds.
	_, err = lease1.EnsurePage(context.Background(), 2*pageSize, src)
	require.Error(t, err)
	z, err := lease2.EnsurePage(context.Background(), 2*pageSize, src)
	require.NoError(t, err)
	assert.False(t, z)
	assert.Equal(t, int32(2), res.copies.Load())

	// Release waits for ops and closes resource only on last lease.
	require.NoError(t, lease1.Release())
	assert.False(t, res.closed.Load())
	_, err = lease1.EnsurePage(context.Background(), 0, src)
	assert.ErrorIs(t, err, ErrBaseLeaseReleased)

	require.NoError(t, lease2.Release())
	assert.True(t, res.closed.Load())
}

const (
	envHelperExitedUffd  = "GO_TEST_HELPER_EXITED_UFFD"
	helperUffdPermDenied = 42
	uffdUserModeOnly     = 1
)

func TestHelperExitedUffdProcess(t *testing.T) {
	if os.Getenv(envHelperExitedUffd) != "1" {
		t.Skip("helper process for TestFaultPageSharedBaselineESRCH")
	}

	pageSize := uintptr(block.PAGE_SIZE)
	uffdFd, err := newFd(syscall.O_CLOEXEC | syscall.O_NONBLOCK)
	if errors.Is(err, syscall.EPERM) {
		uffdFd, err = newFd(syscall.O_CLOEXEC | syscall.O_NONBLOCK | uffdUserModeOnly)
	}
	if errors.Is(err, syscall.EPERM) {
		os.Exit(helperUffdPermDenied)
	}
	require.NoError(t, err)
	defer uffdFd.close()

	require.NoError(t, configureApi(uffdFd, uint64(pageSize), false, true))

	mem, err := unix.Mmap(-1, 0, int(2*pageSize), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	addr := uintptr(unsafe.Pointer(&mem[0]))
	require.NoError(t, register(uffdFd, addr, uint64(2*pageSize), UFFDIO_REGISTER_MODE_MISSING))

	var addrBuf [8]byte
	binary.LittleEndian.PutUint64(addrBuf[:], uint64(addr))
	rights := unix.UnixRights(int(uffdFd))
	require.NoError(t, unix.Sendmsg(3, addrBuf[:], rights, nil, 0))
	os.Exit(0)
}

func TestFaultPageSharedBaselineESRCH(t *testing.T) {
	t.Parallel()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	parentFd := fds[0]
	childFile := os.NewFile(uintptr(fds[1]), "uffd-helper-sock")
	t.Cleanup(func() { _ = syscall.Close(parentFd) })

	var helperOut bytes.Buffer
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHelperExitedUffdProcess$")
	cmd.Env = append(os.Environ(), envHelperExitedUffd+"=1")
	cmd.ExtraFiles = []*os.File{childFile}
	cmd.Stdout = &helperOut
	cmd.Stderr = &helperOut
	require.NoError(t, cmd.Start())
	require.NoError(t, childFile.Close())

	var addrBuf [8]byte
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, recvErr := unix.Recvmsg(parentFd, addrBuf[:], oob, unix.MSG_CMSG_CLOEXEC)

	waitErr := cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == helperUffdPermDenied {
		t.Skip("userfaultfd not permitted in this environment")
	}
	require.NoError(t, waitErr, "helper output:\n%s", helperOut.String())
	require.NoError(t, recvErr)
	require.Equal(t, len(addrBuf), n)

	scms, err := unix.ParseSocketControlMessage(oob[:oobn])
	require.NoError(t, err)
	require.Len(t, scms, 1)
	receivedFds, err := unix.ParseUnixRights(&scms[0])
	require.NoError(t, err)
	require.Len(t, receivedFds, 1)
	uffdFd := receivedFds[0]
	uffdTransferred := false
	t.Cleanup(func() {
		if !uffdTransferred {
			_ = syscall.Close(uffdFd)
		}
	})
	addr := uintptr(binary.LittleEndian.Uint64(addrBuf[:]))

	pageSize := uintptr(block.PAGE_SIZE)
	// A multi-threaded Go child's mm teardown can finish slightly after Wait() returns.
	// Probe page 0 until the kernel reports ESRCH so subsequent assertions are deterministic.
	require.Eventually(t, func() bool {
		return errors.Is(Fd(uffdFd).zero(addr, pageSize, 0), unix.ESRCH)
	}, 2*time.Second, 5*time.Millisecond, "exited child uffd did not reach ESRCH")

	res := &fakeBaseResource{}
	store := &BaseStore{
		entries: make(map[string]*baseEntry),
		create:  func(int64, int64) (baseResource, error) { return res, nil },
	}
	lease, err := store.Acquire("build-esrch", 3*int64(pageSize), int64(pageSize))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lease.Release() })

	readErr := errors.New("backend read failed")
	src := &fakePageReader{
		blockSize: int64(pageSize),
		fn: func(p []byte, off int64) (int, error) {
			clear(p)
			switch off {
			case 0:
				p[0] = 0xAB
				return len(p), nil
			case int64(pageSize):
				return len(p), nil
			default:
				return 0, readErr
			}
		},
	}

	mapping := memory.NewMapping([]memory.Region{{
		BaseHostVirtAddr: addr,
		Size:             3 * pageSize,
		Offset:           0,
		PageSize:         pageSize,
	}})

	log := logger.NewNopLogger()

	u, err := NewUserfaultfdFromFd(uintptr(uffdFd), src, mapping, 0, log)
	require.NoError(t, err)
	uffdTransferred = true
	t.Cleanup(func() { _ = u.Close() })
	u.SetBaseline(lease)

	var onFailureCalled atomic.Int32
	onFailure := func() error {
		onFailureCalled.Add(1)
		return nil
	}

	// Zero page: hits u.fd.zeropage on exited child mm -> kernel returns ESRCH.
	outcome, err := u.faultPage(t.Context(), addr+pageSize, int64(pageSize), pageSize, block.Read, src, onFailure)
	require.NoError(t, err)
	assert.Equal(t, faultDiscarded, outcome)
	assert.Zero(t, onFailureCalled.Load())

	// Data page: hits u.fd.wake on exited child mm (no-op returning 0 on Linux, or ESRCH).
	outcome, err = u.faultPage(t.Context(), addr, 0, pageSize, block.Read, src, onFailure)
	require.NoError(t, err)
	assert.Contains(t, []faultOutcome{faultInstalled, faultDiscarded}, outcome)
	assert.Zero(t, onFailureCalled.Load())

	// Non-ESRCH read failure: must still invoke onFailure and return error.
	outcome, err = u.faultPage(t.Context(), addr+2*pageSize, 2*int64(pageSize), pageSize, block.Read, src, onFailure)
	assert.Equal(t, faultDiscarded, outcome)
	require.ErrorIs(t, err, readErr)
	assert.ErrorContains(t, err, "shared baseline fill")
	assert.Equal(t, int32(1), onFailureCalled.Load())
}
