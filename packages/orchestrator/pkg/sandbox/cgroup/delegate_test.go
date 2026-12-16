package cgroup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsContainerMode(t *testing.T) {
	for _, launcher := range []string{"k8s", "agentpod"} {
		t.Setenv("ORCHESTRATOR_TYPE", launcher)
		assert.True(t, IsContainerMode(), "launcher %q should use container mode", launcher)
	}

	t.Setenv("ORCHESTRATOR_TYPE", "systemd")
	assert.False(t, IsContainerMode())

	// Unset/empty and unknown values default to systemd mode.
	t.Setenv("ORCHESTRATOR_TYPE", "")
	assert.False(t, IsContainerMode())

	t.Setenv("ORCHESTRATOR_TYPE", "nomad")
	assert.False(t, IsContainerMode())
}

func TestParseCgroupNamespaceInode(t *testing.T) {
	t.Parallel()

	ino, err := parseCgroupNamespaceInode("cgroup:[4026531835]")
	require.NoError(t, err)
	assert.Equal(t, uint64(procCgroupInitIno), ino)

	_, err = parseCgroupNamespaceInode("not-a-cgroup-link")
	assert.Error(t, err)
}

func TestParseV2CgroupPath(t *testing.T) {
	t.Parallel()

	rel, err := parseV2CgroupPath("11:memory:/x\n0::/kubepods/pod1/ctr\n")
	require.NoError(t, err)
	assert.Equal(t, "/kubepods/pod1/ctr", rel)

	_, err = parseV2CgroupPath("4:cpu,cpuacct:/x\n")
	assert.Error(t, err)
}

func TestTrimDelegatedSuffix(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/", trimDelegatedSuffix("/"))
	assert.Equal(t, "/kubepods/pod1/ctr", trimDelegatedSuffix("/kubepods/pod1/ctr"))
	assert.Equal(t, "/kubepods/pod1/ctr", trimDelegatedSuffix("/kubepods/pod1/ctr/kasandbox-init"))
	assert.Equal(t, "/", trimDelegatedSuffix("/kasandbox-init"))
}

func newTestMount(t *testing.T) (string, string) {
	t.Helper()

	mount := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(mount, "cgroup.controllers"), []byte("cpu memory"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(mount, "cgroup.procs"), nil, 0o644))

	return mount, filepath.Join(mount, "cgroup.controllers")
}

func TestResolveContainerRootAt(t *testing.T) {
	t.Parallel()

	t.Run("private namespace uses the mount point", func(t *testing.T) {
		t.Parallel()

		mount, _ := newTestMount(t)
		for _, rel := range []string{"/", "/kasandbox-init"} {
			root, err := resolveContainerRootAt(mount, rel, false)
			require.NoError(t, err)
			assert.Equal(t, mount, root)
		}
	})

	t.Run("host namespace uses the scope path", func(t *testing.T) {
		t.Parallel()

		mount, _ := newTestMount(t)
		scope := filepath.Join(mount, "kubepods", "pod1", "ctr")
		require.NoError(t, os.MkdirAll(scope, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(scope, "cgroup.controllers"), []byte("cpu memory"), 0o644))

		for _, rel := range []string{"/kubepods/pod1/ctr", "/kubepods/pod1/ctr/kasandbox-init"} {
			root, err := resolveContainerRootAt(mount, rel, true)
			require.NoError(t, err)
			assert.Equal(t, scope, root)
		}
	})

	t.Run("host namespace at the mount point is rejected", func(t *testing.T) {
		t.Parallel()

		mount, _ := newTestMount(t)
		_, err := resolveContainerRootAt(mount, "/", true)
		assert.Error(t, err)
	})

	t.Run("path outside the mount is rejected", func(t *testing.T) {
		t.Parallel()

		mount, _ := newTestMount(t)
		_, err := resolveContainerRootAt(mount, "/../outside", true)
		assert.Error(t, err)
	})
}

func TestPrepareDelegatedRootsIdempotent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup.procs"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup.threads"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), nil, 0o644))

	require.NoError(t, prepareDelegatedRoots(ctx, root))
	require.NoError(t, prepareDelegatedRoots(ctx, root))

	initDir := filepath.Join(root, initCgroupName)
	sandboxRoot := filepath.Join(root, sandboxRootName)
	_, err := os.Stat(initDir)
	require.NoError(t, err)
	_, err = os.Stat(sandboxRoot)
	require.NoError(t, err)

	// A second delegation must not nest another kasandbox-init.
	_, err = os.Stat(filepath.Join(initDir, initCgroupName))
	assert.True(t, os.IsNotExist(err))
}

func TestRequireCgroupV2At(t *testing.T) {
	t.Parallel()

	assert.Error(t, requireCgroupV2At(t.TempDir()))

	mount := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(mount, "cgroup.controllers"), nil, 0o644))
	assert.NoError(t, requireCgroupV2At(mount))
}
