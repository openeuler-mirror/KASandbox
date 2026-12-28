//go:build linux

package vmm

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSysProcAttrChoosesGroupOrSession(t *testing.T) {
	oldNoTTY, oldSched := noControllingTerminal, sessionSchedules
	t.Cleanup(func() { noControllingTerminal, sessionSchedules = oldNoTTY, oldSched })
	yes := func() bool { return true }
	no := func() bool { return false }

	noControllingTerminal, sessionSchedules = yes, no
	require.Equal(t, &syscall.SysProcAttr{Setpgid: true}, SysProcAttr(), "no terminal: only a group of its own")

	noControllingTerminal, sessionSchedules = no, no
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, SysProcAttr(), "from a terminal: still off the terminal")

	noControllingTerminal, sessionSchedules = yes, yes
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, SysProcAttr(), "autogroup schedules by session: keeps one")
}

func TestAutogroupOn(t *testing.T) {
	assert.True(t, autogroupOn("1"))
	assert.False(t, autogroupOn("0"))
	assert.False(t, autogroupOn(""), "no sysctl: no autogroup")
}

func TestRootCPUCgroup(t *testing.T) {
	controllers := map[string]string{
		"/system.slice":           "cpu memory pids",
		"/system.slice/a.service": "cpu memory pids",
		"/user.slice":             "memory pids",
		"/user.slice/b.scope":     "memory pids",
	}
	of := func(p string) string { return controllers[p] }
	for _, tc := range []struct {
		name, procCgroup string
		root             bool
	}{
		{"v1 cpu at the root", "12:cpu,cpuacct:/\n1:name=systemd:/system.slice/nomad.service", true},
		{"v1 cpu below the root (nomad)", "2:cpu,cpuacct:/nomad/x.start\n1:name=systemd:/system.slice/nomad.service", false},
		{"hybrid: v1 cpu wins over the unified line", "0::/user.slice/b.scope\n3:cpu,cpuacct:/nomad/y", false},
		{"v2 at the root", "0::/", true},
		{"v2 with cpu enabled on the path", "0::/system.slice/a.service", false},
		{"v2 without cpu on the path", "0::/user.slice/b.scope", true},
		{"nothing readable", "", true},
	} {
		assert.Equal(t, tc.root, rootCPUCgroup(tc.procCgroup, of), tc.name)
	}
}
