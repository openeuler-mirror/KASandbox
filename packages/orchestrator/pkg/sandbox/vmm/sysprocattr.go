//go:build linux

package vmm

import (
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

// vmmSetpgid (E2B_VMM_SETPGID, formerly E2B_FC_SETPGID) starts a VMM process in a process group of its own instead of a session of its own,
// unless the orchestrator has a controlling terminal or a session would decide how the VMM is scheduled. setsid() also
// builds a scheduler autogroup whatever kernel.sched_autogroup_enabled says, which walks the runqueue of every possible
// CPU (0.6 to 1 ms with 384 CPUs) on the path of every start and resume. Without a terminal the new session adds
// nothing: the VMM still leads a group whose id is its pid, so signals to the orchestrator's group stay away from it
// and the startup reclaim still kills it by group. With a terminal it keeps a session of its own, so it never shares
// that terminal; where the autogroup schedules it (see sessionSchedules), it keeps one so that each VM keeps its own
// share of the CPU.
var vmmSetpgid = env.SwitchOn("E2B_VMM_SETPGID")

// sessionSchedules reports whether a session of its own changes how a VMM is scheduled: the kernel schedules a task by
// the autogroup of its session only while kernel.sched_autogroup_enabled is 1 and the task is in the root cpu cgroup.
// VMM processes start in the orchestrator's cgroup, so this process's cgroup is the one that counts.
var sessionSchedules = sync.OnceValue(func() bool {
	return autogroupOn(readTrimmed("/proc/sys/kernel/sched_autogroup_enabled")) &&
		rootCPUCgroup(readTrimmed("/proc/self/cgroup"), func(p string) string {
			return readTrimmed(path.Join("/sys/fs/cgroup", p, "cgroup.controllers"))
		})
})

func readTrimmed(name string) string {
	b, err := os.ReadFile(name)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(b))
}

// autogroupOn reads kernel.sched_autogroup_enabled; a kernel without the sysctl has no autogroup.
func autogroupOn(sysctl string) bool {
	return sysctl == "1"
}

// rootCPUCgroup reports whether the task whose /proc/<pid>/cgroup is procCgroup is scheduled in the root cpu cgroup.
// cgroup v1: the hierarchy that carries the cpu controller places it at "/". cgroup v2: no cgroup on its path below
// the root has the cpu controller (controllersOf returns the cgroup.controllers of a path). Anything that cannot be
// read counts as the root, which keeps the session.
func rootCPUCgroup(procCgroup string, controllersOf func(path string) string) bool {
	unified, haveUnified := "", false
	for _, line := range strings.Split(procCgroup, "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			continue
		}
		if fields[1] == "" {
			unified, haveUnified = fields[2], true

			continue
		}
		if slices.Contains(strings.Split(fields[1], ","), "cpu") {
			return fields[2] == "/"
		}
	}
	if !haveUnified {
		return true
	}
	for p := path.Clean("/" + unified); p != "/"; p = path.Dir(p) {
		if slices.Contains(strings.Fields(controllersOf(p)), "cpu") {
			return false
		}
	}

	return true
}

// noControllingTerminal reports whether this process has no controlling terminal: opening /dev/tty fails then.
var noControllingTerminal = sync.OnceValue(func() bool {
	f, err := os.OpenFile("/dev/tty", os.O_RDONLY|syscall.O_NOCTTY, 0)
	if err != nil {
		return true
	}
	f.Close()

	return false
})

// SysProcAttr returns how a VMM process detaches from the orchestrator: a new process group, or a new session.
func SysProcAttr() *syscall.SysProcAttr {
	if vmmSetpgid && noControllingTerminal() && !sessionSchedules() {
		return &syscall.SysProcAttr{Setpgid: true}
	}

	return &syscall.SysProcAttr{Setsid: true} // Create a new session
}
