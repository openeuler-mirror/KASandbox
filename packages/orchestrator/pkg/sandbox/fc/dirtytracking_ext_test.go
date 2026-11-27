//go:build linux

package fc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// stubDirtyTrackingProbes replaces the hardware and Firecracker probes for the
// rest of the test and returns the binary paths the Firecracker probe was
// asked about.
func stubDirtyTrackingProbes(t *testing.T, hardware bool, fcCheckpoints func(string) bool) *[]string {
	t.Helper()

	oldHardware, oldFirecracker := hardwareDirtyTrackingProbe, checkpointFirecrackerProbe
	t.Cleanup(func() { hardwareDirtyTrackingProbe, checkpointFirecrackerProbe = oldHardware, oldFirecracker })

	asked := &[]string{}
	hardwareDirtyTrackingProbe = func() bool { return hardware }
	checkpointFirecrackerProbe = func(path string) bool {
		*asked = append(*asked, path)

		return fcCheckpoints(path)
	}

	return asked
}

// setTrackDirtyPagesEnv sets FC_TRACK_DIRTY_PAGES for the rest of the test, or
// unsets it when value is nil.
func setTrackDirtyPagesEnv(t *testing.T, value *string) {
	t.Helper()

	if value == nil {
		t.Setenv("FC_TRACK_DIRTY_PAGES", "")
		require.NoError(t, os.Unsetenv("FC_TRACK_DIRTY_PAGES"))

		return
	}
	t.Setenv("FC_TRACK_DIRTY_PAGES", *value)
}

//nolint:paralleltest // replaces package-level probes and sets FC_TRACK_DIRTY_PAGES
func TestTrackDirtyPagesFollowsTheFirecrackerBinary(t *testing.T) {
	const fcPath = "/fc-versions/v1.14.4/firecracker"
	str := func(s string) *string { return &s }

	cases := []struct {
		name          string
		env           *string
		hardware      bool
		fcCheckpoints bool
		want          bool
		probesBinary  bool
	}{
		{name: "unset, hardware and a checkpoint Firecracker: on", hardware: true, fcCheckpoints: true, want: true, probesBinary: true},
		{name: "unset, hardware but a Firecracker without checkpoints: off", hardware: true, fcCheckpoints: false, want: false, probesBinary: true},
		{name: "unset, no hardware, checkpoint Firecracker: off", hardware: false, fcCheckpoints: true, want: false},
		{name: "unset, no hardware, no checkpoints: off", hardware: false, fcCheckpoints: false, want: false},
		{name: "true forces on without hardware or checkpoints", env: str("true"), want: true},
		{name: "true forces on with hardware and no checkpoints", env: str("true"), hardware: true, want: true},
		{name: "false forces off with hardware and checkpoints", env: str("false"), hardware: true, fcCheckpoints: true, want: false},
		{name: "any other value forces off", env: str("1"), hardware: true, fcCheckpoints: true, want: false},
		{name: "empty forces off", env: str(""), hardware: true, fcCheckpoints: true, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asked := stubDirtyTrackingProbes(t, tc.hardware, func(string) bool { return tc.fcCheckpoints })
			setTrackDirtyPagesEnv(t, tc.env)

			require.Equal(t, tc.want, trackDirtyPages(probeDirtyTrackingHost(), fcPath))
			if tc.probesBinary {
				require.Equal(t, []string{fcPath}, *asked, "the decision must come from this sandbox's binary")
			} else {
				require.Empty(t, *asked, "the binary must not be read when it cannot change the answer")
			}
		})
	}
}

//nolint:paralleltest // replaces package-level probes and sets FC_TRACK_DIRTY_PAGES
func TestTrackDirtyPagesIsPerBinaryAndCached(t *testing.T) {
	stubDirtyTrackingProbes(t, true, FCSupportsCheckpoints)
	setTrackDirtyPagesEnv(t, nil)
	host := probeDirtyTrackingHost()
	require.True(t, host.Hardware)
	require.False(t, host.EnvSet)

	dir := t.TempDir()
	stock := filepath.Join(dir, "stock")
	require.NoError(t, os.WriteFile(stock, []byte("snapshot_type snapshot_path mem_file_path xxxxxxxxxxxxxxxxx"), 0o755))
	withCheckpoints := filepath.Join(dir, "checkpoints")
	require.NoError(t, os.WriteFile(withCheckpoints, []byte("snapshot_type snapshot_path mem_file_path dirty_bitmap_path"), 0o755))

	require.False(t, trackDirtyPages(host, stock))
	require.True(t, trackDirtyPages(host, withCheckpoints))
	require.False(t, trackDirtyPages(host, filepath.Join(dir, "missing")))

	// Same size and modification time: the cached answer stands, so a VM
	// start does not read the binary again.
	info, err := os.Stat(withCheckpoints)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(withCheckpoints, []byte("snapshot_type snapshot_path mem_file_path xxxxxxxxxxxxxxxxx"), 0o755))
	require.NoError(t, os.Chtimes(withCheckpoints, time.Time{}, info.ModTime()))
	require.True(t, trackDirtyPages(host, withCheckpoints))
}

func TestTrackDirtyPagesReasonNamesTheRule(t *testing.T) {
	t.Parallel()

	require.Contains(t, dirtyTrackingReason(DirtyTrackingHost{Hardware: true}), "dirty_bitmap_path")
	require.Contains(t, dirtyTrackingReason(DirtyTrackingHost{}), "off for every VM")
	require.Contains(t, dirtyTrackingReason(DirtyTrackingHost{EnvSet: true, Env: "true", Hardware: false}), "on for every VM")
	require.Contains(t, dirtyTrackingReason(DirtyTrackingHost{EnvSet: true, Env: "false", Hardware: true}), "off for every VM")
}
