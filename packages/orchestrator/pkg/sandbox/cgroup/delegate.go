package cgroup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// Container-mode delegation.
//
// The orchestrator runs as PID 1 of an agentpod container. cgroup v2 forbids
// enabling controllers on a cgroup that still has processes in it (the
// "no internal process" rule), and the container cgroup holds the orchestrator
// itself. So before any sandbox cgroup can be created, the container root must
// be made empty:
//
//	container root (/sys/fs/cgroup)
//	├── kasandbox-init   <- every process of the container is moved here
//	└── e2b              <- sandbox root, always empty, sbx-* live below it
//
// This mirrors the bare-metal layout (whose root is /sys/fs/cgroup/e2b) while
// keeping the sandboxes accounted to the container/Pod.
const (
	// initCgroupName holds the container's own processes (orchestrator PID 1
	// and anything else started in the same container).
	initCgroupName = "kasandbox-init"
	// sandboxRootName mirrors the bare-metal sandbox root.
	sandboxRootName = "e2b"
	// procCgroupInitIno is the kernel-fixed inode of the initial cgroup
	// namespace (PROC_CGROUP_INIT_INO). Any other inode means the container
	// runs in its own (private) cgroup namespace, where /sys/fs/cgroup is the
	// container root.
	procCgroupInitIno = 0xEFFFFFFB
)

// IsContainerMode reports whether the orchestrator runs as a Pod/container and
// therefore needs its own cgroup root delegated. The deployment's
// ORCHESTRATOR_TYPE is the only signal: k8s and agentpod both mean a
// Pod/container, everything else (systemd, unset, unreadable) keeps the native
// node-global root.
func IsContainerMode() bool {
	switch env.GetEnv("ORCHESTRATOR_TYPE", "systemd") {
	case "k8s", "agentpod":
		return true
	default:
		return false
	}
}

// UnsupportedError reports that the host cannot provide the cgroup v2 features
// the container-mode sandbox accounting needs. Callers should fail fast with
// this message instead of degrading silently.
type UnsupportedError struct {
	Reason string
	Detail string
}

func (e *UnsupportedError) Error() string {
	if e.Detail == "" {
		return "cgroup v2 unsupported: " + e.Reason
	}

	return fmt.Sprintf("cgroup v2 unsupported: %s (detail: %s)", e.Reason, e.Detail)
}

// DelegateContainerRoot prepares the container cgroup for sandbox cgroups and
// returns the root that sandbox cgroups must be created under (…/e2b).
//
// It is idempotent: if the container root is already empty and both cgroups
// exist, it only re-applies the controller settings.
func DelegateContainerRoot(ctx context.Context) (string, error) {
	root, err := containerCgroupRoot()
	if err != nil {
		return "", err
	}

	if err := prepareDelegatedRoots(ctx, root); err != nil {
		return "", err
	}

	sandboxRoot := filepath.Join(root, sandboxRootName)
	logger.L().Info(ctx, "delegated container cgroup",
		zap.String("container_root", root),
		zap.String("sandbox_root", sandboxRoot),
	)

	return sandboxRoot, nil
}

// prepareDelegatedRoots makes root safe to host controllers and ensures the
// kasandbox-init/e2b children exist. It is idempotent: when root is already
// empty and the children exist, it only re-applies the controller settings.
func prepareDelegatedRoots(ctx context.Context, root string) error {
	initDir := filepath.Join(root, initCgroupName)
	sandboxRoot := filepath.Join(root, sandboxRootName)

	if err := os.MkdirAll(initDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", initDir, err)
	}

	if err := moveAllProcesses(ctx, root, initDir); err != nil {
		return err
	}

	if err := os.MkdirAll(sandboxRoot, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", sandboxRoot, err)
	}

	// The sandbox root must stay empty: the orchestrator never writes its own
	// processes there, it only exists to hold sbx-* children.
	if procs, err := os.ReadFile(filepath.Join(sandboxRoot, "cgroup.procs")); err == nil {
		if strings.TrimSpace(string(procs)) != "" {
			return fmt.Errorf("%s must not contain processes, found %q", sandboxRoot, strings.TrimSpace(string(procs)))
		}
	}

	controllers := availableControllers(filepath.Join(root, "cgroup.controllers"))
	for _, dir := range []string{root, sandboxRoot} {
		if err := enableControllers(dir, controllers); err != nil {
			return err
		}
	}

	return nil
}

// containerCgroupRoot resolves the cgroup that belongs to this container.
//
// The namespace inode decides how /proc/self/cgroup is interpreted:
//   - private namespace: /sys/fs/cgroup is the container root, regardless of
//     the current path (which becomes 0::/kasandbox-init after delegation);
//   - host namespace: the path from /proc/self/cgroup identifies the container
//     scope; a trailing /kasandbox-init is stripped so a restarted orchestrator
//     resolves the same root instead of nesting a second kasandbox-init.
func containerCgroupRoot() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("read /proc/self/cgroup: %w", err)
	}

	rel, err := parseV2CgroupPath(string(data))
	if err != nil {
		return "", err
	}

	initial, err := cgroupNamespaceIsInitial()
	if err != nil {
		return "", err
	}

	return resolveContainerRootAt(cgroupV2MountPoint, rel, initial)
}

// parseV2CgroupPath returns the path from the unified "0::<path>" entry.
func parseV2CgroupPath(data string) (string, error) {
	for line := range strings.SplitSeq(data, "\n") {
		if strings.HasPrefix(line, "0::") {
			return strings.TrimSpace(strings.TrimPrefix(line, "0::")), nil
		}
	}

	return "", &UnsupportedError{
		Reason: "the node runs a cgroup v1 hierarchy (no \"0::\" entry in /proc/self/cgroup); " +
			"container-scoped sandbox accounting needs cgroup v2 (systemd.unified_cgroup_hierarchy=1)",
		Detail: strings.TrimSpace(data),
	}
}

// cgroupNamespaceIsInitial reports whether the process runs in the initial
// (host) cgroup namespace.
func cgroupNamespaceIsInitial() (bool, error) {
	link, err := os.Readlink("/proc/self/ns/cgroup")
	if err != nil {
		return false, fmt.Errorf("read /proc/self/ns/cgroup: %w", err)
	}

	ino, err := parseCgroupNamespaceInode(link)
	if err != nil {
		return false, err
	}

	return ino == procCgroupInitIno, nil
}

// parseCgroupNamespaceInode parses "cgroup:[4026531835]" (or a numeric value).
func parseCgroupNamespaceInode(link string) (uint64, error) {
	open := strings.Index(link, "[")
	closeIdx := strings.Index(link, "]")
	if open == -1 || closeIdx <= open {
		return 0, fmt.Errorf("unexpected cgroup namespace link %q", link)
	}

	ino, err := strconv.ParseUint(link[open+1:closeIdx], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse cgroup namespace inode %q: %w", link, err)
	}

	return ino, nil
}

// trimDelegatedSuffix removes a trailing /kasandbox-init, which is where the
// delegation moves the container processes. Without it a second delegation (or
// an orchestrator restart in the same container) would treat kasandbox-init as
// the container root and create nested kasandbox-init/e2b cgroups.
func trimDelegatedSuffix(rel string) string {
	clean := filepath.Clean(rel)
	if clean == "/" || clean == "." {
		return clean
	}
	if filepath.Base(clean) == initCgroupName {
		return filepath.Dir(clean)
	}

	return clean
}

// resolveContainerRootAt is the testable core of containerCgroupRoot. mount is
// /sys/fs/cgroup in production; tests pass a temporary hierarchy.
func resolveContainerRootAt(mount, rel string, initial bool) (string, error) {
	root := mount
	if initial {
		rel = trimDelegatedSuffix(rel)
		root = filepath.Join(mount, rel)
		if root == mount {
			return "", fmt.Errorf("container cgroup resolved to the node root %s; run the orchestrator in a Pod cgroup (host cgroup namespace) or a private cgroup namespace", root)
		}
		if !strings.HasPrefix(root, mount+string(os.PathSeparator)) {
			return "", fmt.Errorf("container cgroup %s is outside %s", root, mount)
		}
	}

	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		return "", fmt.Errorf("container cgroup %s is not a cgroup v2 directory: %w", root, err)
	}

	return root, nil
}

// moveAllProcesses moves every process of the container root into dst and
// verifies the root is empty afterwards. Writing a PID to cgroup.procs moves the
// whole thread group, so one write per PID is enough.
func moveAllProcesses(ctx context.Context, root, dst string) error {
	procs, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err != nil {
		return fmt.Errorf("read %s/cgroup.procs: %w", root, err)
	}

	for _, pid := range strings.Fields(string(procs)) {
		if err := os.WriteFile(filepath.Join(dst, "cgroup.procs"), []byte(pid), 0); err != nil {
			return fmt.Errorf("move pid %s to %s: %w", pid, dst, err)
		}
	}

	leftover, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err != nil {
		return fmt.Errorf("read %s/cgroup.procs: %w", root, err)
	}
	if trimmed := strings.TrimSpace(string(leftover)); trimmed != "" {
		return fmt.Errorf("container cgroup %s still has processes after delegation: %q", root, trimmed)
	}

	// A threaded cgroup can keep threads in cgroup.threads while cgroup.procs
	// looks empty; such a cgroup cannot enable controllers either.
	threads, err := os.ReadFile(filepath.Join(root, "cgroup.threads"))
	if err == nil {
		if trimmed := strings.TrimSpace(string(threads)); trimmed != "" {
			return fmt.Errorf("container cgroup %s still has threads after delegation: %q", root, trimmed)
		}
	}

	logger.L().Debug(ctx, "container cgroup delegated", zap.String("root", root), zap.String("init", dst))

	return nil
}

// availableControllers returns the controllers the parent provides, limited to
// the ones the sandbox design uses (cpu and memory, like the native e2b root).
// pids/hugetlb are only added by the optional CGROUP_EXTRA_LIMITS extension.
func availableControllers(path string) []string {
	want := []string{"cpu", "memory"}

	data, err := os.ReadFile(path)
	if err != nil {
		return want
	}

	provided := strings.Fields(string(data))
	out := make([]string, 0, len(want))
	for _, c := range want {
		if slices.Contains(provided, c) {
			out = append(out, c)
		}
	}

	return out
}

func enableControllers(dir string, controllers []string) error {
	if len(controllers) == 0 {
		return fmt.Errorf("no controllers to enable under %s", dir)
	}

	values := make([]string, 0, len(controllers))
	for _, c := range controllers {
		values = append(values, "+"+c)
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte(strings.Join(values, " ")), 0); err != nil {
		return fmt.Errorf("enable controllers %v under %s: %w", controllers, dir, err)
	}

	return nil
}
