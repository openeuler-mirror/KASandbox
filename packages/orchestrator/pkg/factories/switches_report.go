package factories

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// switchKind is how the code reading a switch takes its value. A wrong value or a switch whose precondition is off
// silently leaves it off, so ReportSwitches checks the environment against switchSpecs once at start.
type switchKind int

const (
	kindBool   switchKind = iota // true or false (1/0, yes/no, on/off also taken, see env.SwitchValues); unset or empty is off
	kindInt                      // an integer; the meaning of 0 and less depends on the switch
	kindTruthy                   // 1/true/yes/on, 0/false/no/off
	kindEnum                     // one of values
	kindAny                      // any value
)

type switchSpec struct {
	kind   switchKind
	values []string // kindEnum
	// needs are the switches without which this one has no effect.
	needs []string
}

var switchSpecs = map[string]switchSpec{
	// Start limits
	"MAX_STARTING_INSTANCES_PER_NODE": {kind: kindInt},
	"MAX_STARTING_INSTANCES_SCOPE":    {kind: kindEnum, values: []string{"create", "vm"}},
	"E2B_SNAPSHOT_SLOT_SCOPE_VM":      {kind: kindBool},
	// Start chain
	"E2B_VMM_NETNS_EXEC_HELPER":   {kind: kindAny},
	"E2B_VMM_DIRECT_HELPER":       {kind: kindBool},
	"E2B_VMM_SLIM_MOUNT_NS":       {kind: kindBool},
	"E2B_VMM_SPAWNER":             {kind: kindInt},
	"E2B_FC_SETPGID":              {kind: kindBool},
	"E2B_VMM_EXIT_NETPOLL":        {kind: kindBool},
	"SOCKET_WAIT_TIMEOUT_SECONDS": {kind: kindInt},
	// Network slots and firewall (the pool sizes are checked with the rest of the configuration)
	"E2B_SLOT_DISABLE_IPV6":         {kind: kindBool},
	"E2B_FW_KEEPER_CLOSE":           {kind: kindBool, needs: []string{"E2B_VMM_SLIM_MOUNT_NS", "E2B_PAUSE_DEFER_FC_EXIT"}},
	"E2B_FW_STICKY_CONN":            {kind: kindBool, needs: []string{"E2B_VMM_SLIM_MOUNT_NS"}},
	"E2B_THROWAWAY_SLOT_RETURN_NOW": {kind: kindBool},
	// NBD rootfs
	"E2B_NBD_ASYNC_TEARDOWN":   {kind: kindBool},
	"E2B_NBD_QUIET_DISCONNECT": {kind: kindBool},
	"E2B_NBD_WRITE_BUF_POOL":   {kind: kindBool},
	"E2B_NBD_FAIL_FAST":        {kind: kindBool},
	// Guest memory and the memfd export
	"E2B_UFFD_MINOR_MAX_STARTING":   {kind: kindInt},
	"E2B_UFFD_PREFETCH_COPIERS":     {kind: kindInt},
	"E2B_NUMA_SPREAD_WORKERS":       {kind: kindBool},
	"E2B_MEMFD_COPY_PWRITE":         {kind: kindBool},
	"E2B_SKIP_UNCHANGED_MAX_BLOCKS": {kind: kindInt},
	"E2B_CACHE_META_SKIP_FSYNC":     {kind: kindBool},
	"E2B_FS_STORE_LINK":             {kind: kindBool},
	// Pause, checkpoint and resume
	"E2B_PAUSE_DEFER_FC_EXIT":        {kind: kindBool, needs: []string{"E2B_NBD_ASYNC_TEARDOWN"}},
	"E2B_INPLACE_CHECKPOINT":         {kind: kindBool},
	"E2B_CHECKPOINT_EXPEDITE_EXPORT": {kind: kindBool, needs: []string{"E2B_SKIP_UNCHANGED_MAX_BLOCKS"}},
	"E2B_INHERIT_PREFETCH":           {kind: kindEnum, values: []string{"checkpoint", "pause", "all"}},
	"E2B_HARVEST_FAULT_ONLY":         {kind: kindBool},
	// Read by Firecracker
	"FC_PREGROW_STACK_KB": {kind: kindInt},
	// Feature flags without LaunchDarkly
	"E2B_FF_OVERRIDES":                     {kind: kindAny},
	"E2B_BUILD_KERNEL_CMDLINE_ARGS":        {kind: kindAny},
	"E2B_FF_USE_SYNC_WP":                   {kind: kindTruthy},
	"E2B_FF_IN_PLACE_CHECKPOINT":           {kind: kindTruthy},
	"E2B_FF_DEFER_MEMORY_EXPORT":           {kind: kindTruthy},
	"E2B_FF_COLLAPSE_ENVD_HEAP":            {kind: kindTruthy},
	"E2B_FF_PAUSE_RESUME_PREFETCH_HARVEST": {kind: kindTruthy},
	"E2B_FF_PAUSE_RESUME_PREFETCH_CONSUME": {kind: kindTruthy},
	"E2B_FF_PAUSE_WAIT_UPLOAD":             {kind: kindTruthy},
	"E2B_FF_PAUSE_WAIT_PREFETCH_READY":     {kind: kindTruthy},
	"E2B_FF_RESUME_PREFETCH_SOURCE":        {kind: kindAny},
}

// removedSwitches are the switches whose behaviour is always on now, with their former names. A configuration written for
// an older orchestrator may still set them.
var removedSwitches = []string{
	"E2B_VMM_PREPARE_VM", "E2B_FC_PREPARE_VM",
}

// otherE2BVariables are the E2B_ variables that are no orchestrator switch: set by it for its helpers, or read by
// tools, tests or other services.
var otherE2BVariables = []string{
	"E2B_VMM_SPAWNER_SERVE", "E2B_VMM_NETNS_FD", "E2B_VMM_MOUNT_PRIVATE", "E2B_VMM_START_SCRIPT_DIAG",
	"E2B_DEBUG", "E2B_API_KEY", "E2B_DOMAIN", "E2B_BENCH_FDS", "E2B_CHRONY_PHC", "E2B_ID_LIKE",
	"E2B_LIVE_S3_BUCKET", "E2B_LIVE_S3_LARGE_MB", "E2B_UFFD_KERNEL_SEMANTICS",
	"E2B_WP_HANDLERS", "E2B_WP_PAGES", "E2B_WP_ROUNDS", "E2B_USE_HUGE_PAGES",
}

var truthyOn, truthyOff = []string{"1", "true", "yes", "on"}, []string{"0", "false", "no", "off"}

// switchOn reports whether value turns the switch on, as the code reading it takes it.
func switchOn(name, value string) bool {
	spec := switchSpecs[name]
	v := strings.ToLower(strings.TrimSpace(value))
	switch spec.kind {
	case kindBool:
		return env.SwitchValueOn(value)
	case kindInt:
		n, err := strconv.Atoi(v)

		return err == nil && n > 0
	case kindTruthy:
		return slices.Contains(truthyOn, v)
	default:
		return v != ""
	}
}

// valueProblem says what is wrong with value for a switch of spec, or "".
func valueProblem(name, value string, spec switchSpec) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch spec.kind {
	case kindBool:
		if !slices.Contains(env.SwitchValues.On, v) && !slices.Contains(env.SwitchValues.Off, v) {
			return fmt.Sprintf("%s=%q is neither true nor false, so it is off", name, value)
		}
	case kindInt:
		if _, err := strconv.Atoi(v); err != nil {
			return fmt.Sprintf("%s=%q is not an integer: the switch keeps its default", name, value)
		}
	case kindTruthy:
		if !slices.Contains(truthyOn, v) && !slices.Contains(truthyOff, v) {
			return fmt.Sprintf("%s=%q is none of 1/true/yes/on or 0/false/no/off", name, value)
		}
	case kindEnum:
		if !slices.Contains(spec.values, v) {
			return fmt.Sprintf("%s=%q is none of %s: the switch keeps its default", name, value, strings.Join(spec.values, ", "))
		}
	case kindAny:
	}

	return ""
}

// checkSwitches returns the switches set in environ as NAME=VALUE in name order, the problems (a value a switch does not
// take, a switch on without one it needs), the names of the E2B_ variables that are no switch, and a note for each
// switch set under its former name (env.LegacySwitchNames), which is read as the switch unless the new name is set, and
// for each removed one.
func checkSwitches(environ []string) (set, problems, unknown, renamed []string) {
	values := map[string]string{}
	formerOf := map[string]string{}
	for name, former := range env.LegacySwitchNames {
		formerOf[former] = name
	}
	legacy := map[string]string{}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if name, isFormer := formerOf[k]; isFormer {
			if strings.TrimSpace(v) != "" {
				legacy[name] = v
			}

			continue
		}
		if _, known := switchSpecs[k]; known {
			// An empty value is the default: deployment templates render a variable left out of .env as empty.
			if strings.TrimSpace(v) != "" {
				values[k] = v
			}

			continue
		}
		if slices.Contains(removedSwitches, k) {
			if strings.TrimSpace(v) != "" {
				renamed = append(renamed, fmt.Sprintf("%s=%s is ignored: what it turned on is always on now; remove it", k, v))
			}

			continue
		}
		if strings.HasPrefix(k, "E2B_") && !slices.Contains(otherE2BVariables, k) {
			unknown = append(unknown, k)
		}
	}
	for name, v := range legacy {
		former := env.LegacySwitchNames[name]
		if _, set := values[name]; set {
			renamed = append(renamed, fmt.Sprintf("%s is ignored: %s is set", former, name))

			continue
		}
		values[name] = v
		renamed = append(renamed, fmt.Sprintf("%s is read as %s; rename it", former, name))
	}
	slices.Sort(renamed)
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, name := range names {
		value, spec := values[name], switchSpecs[name]
		set = append(set, name+"="+value)
		if p := valueProblem(name, value, spec); p != "" {
			problems = append(problems, p)

			continue
		}
		if !switchOn(name, value) {
			continue
		}
		for _, need := range spec.needs {
			if !switchOn(need, values[need]) {
				problems = append(problems, fmt.Sprintf("%s is on but has no effect without %s", name, need))
			}
		}
	}
	slices.Sort(unknown)

	return set, problems, unknown, renamed
}

// ReportSwitches checks and reports the switches of the process environment.
func ReportSwitches(ctx context.Context) {
	set, problems, unknown, renamed := checkSwitches(os.Environ())
	if len(renamed) > 0 {
		logger.L().Warn(ctx, "switches renamed or removed", zap.Strings("renamed", renamed))
	}
	for _, p := range problems {
		logger.L().Error(ctx, "switch misconfigured", zap.String("problem", p))
	}
	if len(unknown) > 0 {
		logger.L().Warn(ctx, "E2B_ variables that are no switch of the orchestrator; misspelled?", zap.Strings("names", unknown))
	}
	logger.L().Info(ctx, "effective switches", zap.Strings("set", set), zap.Int("problems", len(problems)))
}
