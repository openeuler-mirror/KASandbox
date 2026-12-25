//go:build linux

package vmm

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSysProcAttrChoosesGroupOrSession(t *testing.T) {
	oldSet, oldNoTTY, oldSched := vmmSetpgid, noControllingTerminal, sessionSchedules
	t.Cleanup(func() { vmmSetpgid, noControllingTerminal, sessionSchedules = oldSet, oldNoTTY, oldSched })
	yes := func() bool { return true }
	no := func() bool { return false }

	vmmSetpgid, noControllingTerminal, sessionSchedules = false, yes, no
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, SysProcAttr(), "off: a session of its own as before")

	vmmSetpgid, noControllingTerminal, sessionSchedules = true, yes, no
	require.Equal(t, &syscall.SysProcAttr{Setpgid: true}, SysProcAttr(), "on, no terminal: only a group of its own")

	vmmSetpgid, noControllingTerminal, sessionSchedules = true, no, no
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, SysProcAttr(), "on, from a terminal: still off the terminal")

	vmmSetpgid, noControllingTerminal, sessionSchedules = true, yes, yes
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, SysProcAttr(), "on, autogroup schedules by session: keeps one")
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
