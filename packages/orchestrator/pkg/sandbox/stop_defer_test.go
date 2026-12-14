//go:build linux

package sandbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/artifact"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/cgroup"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

type stopRecordingMemory struct {
	uffd.MemoryBackend

	stopped atomic.Bool
}

func (m *stopRecordingMemory) Stop() error {
	m.stopped.Store(true)

	return nil
}

type pathRootfs struct {
	rootfs.Provider

	path string
}

func (r pathRootfs) Path() (string, error) { return r.path, nil }

func TestStopOfSandboxWhoseFirecrackerNeverStarted(t *testing.T) { //nolint:paralleltest // sets PATH and TMPDIR, mutates package-level state
	oldDefer := deferFCExit
	t.Cleanup(func() { deferFCExit = oldDefer })
	for _, deferExit := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferFCExit=%t", deferExit), func(t *testing.T) {
			deferFCExit = deferExit
			dir := t.TempDir()
			// The start chain begins with unshare from PATH; this one makes cmd.Start fail with an exec format error.
			bin := filepath.Join(dir, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "unshare"), []byte("not a program\n"), 0o755))
			t.Setenv("PATH", bin)
			t.Setenv("TMPDIR", dir)
			config := cfg.BuilderConfig{
				FirecrackerVersionsDir: filepath.Join(dir, "fc"),
				HostKernelsDir:         filepath.Join(dir, "kernels"),
				StorageConfig:          storage.Config{SandboxCacheDir: dir},
			}
			versions := fc.Config{FirecrackerVersion: "v0", KernelVersion: "vmlinux-0"}
			for _, path := range []string{
				filepath.Join(config.FirecrackerVersionsDir, versions.FirecrackerVersion, utils.TargetArch(), artifact.FirecrackerBinaryName),
				filepath.Join(config.HostKernelsDir, versions.KernelVersion, utils.TargetArch(), artifact.KernelFileName),
			} {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, nil, 0o755))
			}
			slot, err := network.NewSlot("test", 1, network.Config{}, network.NoopEgressProxy{})
			require.NoError(t, err)
			files := storage.CachePaths{}.NewSandboxFiles("test")
			p, err := fc.NewProcess(t.Context(), context.WithoutCancel(t.Context()), config, slot, files, versions,
				pathRootfs{path: filepath.Join(dir, "rootfs")}, fc.RootfsPaths{TemplateVersion: 2})
			require.NoError(t, err)
			err = p.Resume(t.Context(), sbxlogger.SandboxMetadata{SandboxID: "test"}, filepath.Join(dir, "uffd.sock"),
				nil, make(chan struct{}), nil, cgroup.NoCgroupFD, false, false, fc.RateLimiterConfig{}, fc.RateLimiterConfig{}, "")
			require.ErrorContains(t, err, "error starting fc process")
			require.ErrorContains(t, err, "exec format error")
			memory := &stopRecordingMemory{}
			cleanup := NewCleanup()
			s := &Sandbox{
				Resources: &Resources{memory: memory},
				Metadata:  &Metadata{Runtime: RuntimeMetadata{SandboxID: "test"}},
				process:   p,
				cleanup:   cleanup,
				Checks:    &Checks{},
			}
			// Like the stop the resume registers, run by Cleanup.Run with a context that is never canceled, then the
			// wait of the release of the sandbox resources.
			stopped := make(chan error, 1)
			go func() {
				err := s.Stop(context.WithoutCancel(t.Context()))
				cleanup.waitFCExit(context.WithoutCancel(t.Context()))
				stopped <- err
			}()
			select {
			case err := <-stopped:
				require.ErrorContains(t, err, "vmm process not started")
			case <-time.After(10 * time.Second):
				t.Fatal("the sandbox stop or the release of its resources waited for the exit of a Firecracker that never started")
			}
			require.Eventually(t, memory.stopped.Load, 10*time.Second, 10*time.Millisecond)
		})
	}
}
