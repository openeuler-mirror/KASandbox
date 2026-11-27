//go:build linux

package fc

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"
)

var (
	usableNetnsExecHelpers sync.Map
	// unusableNetnsExecHelpers holds when a helper was last found unusable,
	// so a broken one is not run again on every start.
	unusableNetnsExecHelpers sync.Map
	missingNetnsExecHelper   sync.Once
	// probeNetnsExecHelperMu lets one start probe a helper while the starts
	// that come with it wait for the cached result.
	probeNetnsExecHelperMu sync.Mutex
)

const (
	netnsExecHelperRecheck      = time.Minute
	netnsExecHelperProbeTimeout = 5 * time.Second
)

// netnsExecHelperUsable reports whether the helper is an executable file that
// runs. The start script falls back to ip netns exec otherwise: the pinned
// mount namespace falls back to running the same script, so a node without a
// working helper would fail every sandbox start, with exit code 127 when it is
// missing and 126 when it is built for another architecture. The helper is
// run once without arguments, which prints its usage and exits 2. A usable
// helper is remembered; an unusable one is checked again after a minute, so
// one installed or fixed later is picked up. A helper that could not be
// started for want of resources is probed again on the next start: the
// fallback can fail too, and only that start should pay for it.
func netnsExecHelperUsable(path string) bool {
	if usable, known := knownNetnsExecHelper(path); known {
		return usable
	}

	probeNetnsExecHelperMu.Lock()
	defer probeNetnsExecHelperMu.Unlock()
	if usable, known := knownNetnsExecHelper(path); known {
		return usable
	}

	// LookPath checks a path for an executable file and looks a bare name up
	// in PATH, as the start script's shell does.
	resolved, err := exec.LookPath(path)
	lasting := true
	if err == nil {
		lasting, err = probeNetnsExecHelper(resolved)
	}
	if err != nil {
		if lasting {
			unusableNetnsExecHelpers.Store(path, time.Now())
		}
		missingNetnsExecHelper.Do(func() {
			zap.L().Warn("fc netns exec helper is not usable, starting firecracker with ip netns exec",
				zap.String("path", path), zap.Error(err))
		})

		return false
	}
	unusableNetnsExecHelpers.Delete(path)
	usableNetnsExecHelpers.Store(path, struct{}{})

	return true
}

func knownNetnsExecHelper(path string) (usable, known bool) {
	if _, ok := usableNetnsExecHelpers.Load(path); ok {
		return true, true
	}
	if at, ok := unusableNetnsExecHelpers.Load(path); ok && time.Since(at.(time.Time)) < netnsExecHelperRecheck {
		return false, true
	}

	return false, false
}

// probeNetnsExecHelper runs the helper without arguments. It prints its usage
// and exits 2; anything else, such as 126 for a binary of another
// architecture, 127, a signal or no exit within the timeout, means it cannot
// run here. lasting is false when the helper could not be started for a
// reason that says nothing about it, such as fork failing with EAGAIN.
func probeNetnsExecHelper(path string) (lasting bool, err error) {
	if err := checkNetnsExecHelperArch(path); err != nil {
		return true, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), netnsExecHelperProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, path)
	cmd.Env = append(os.Environ(), "GOMAXPROCS=1")
	err = cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr) && exitErr.ExitCode() == 2:
		return false, nil
	case err == nil:
		return true, errors.New("exited 0 without arguments, expected the usage exit 2")
	case errors.As(err, &exitErr), ctx.Err() != nil,
		errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOEXEC):
		return true, err
	default:
		return false, err
	}
}

var netnsExecHelperMachine = map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}

// checkNetnsExecHelperArch rejects an ELF helper built for another
// architecture, which a binfmt handler such as qemu-user would run, slowly,
// with the usage exit 2. Files that are not ELF, such as scripts, are left to
// the probe.
func checkNetnsExecHelperArch(path string) error {
	want, ok := netnsExecHelperMachine[runtime.GOARCH]
	if !ok {
		return nil
	}
	f, err := elf.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if f.Machine != want {
		return fmt.Errorf("built for %s, this host runs %s", f.Machine, want)
	}

	return nil
}
