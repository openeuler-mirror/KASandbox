package factories

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// The switches of this tree are environment variables, each read where it is
// used and in its own way (docs/SWITCHES.md): most turn on only with "1",
// some take an integer and fall back to their default on anything else, a few
// take 1/true/yes/on. A value such as E2B_TAP_HOLD=true, a switch whose
// precondition is off, or a misspelled name was silently a switch that is
// off, and nothing showed which switches a node actually ran with.
// ReportSwitches checks the environment once at start against the table
// below, logs each problem, logs the switches that are set, and reports them
// as orchestrator.config.switch{name,value}.

type switchKind int

const (
	kindOne     switchKind = iota // on with "1" only
	kindInt                       // an integer; the meaning of 0 and less depends on the switch
	kindTruthy                    // 1/true/yes/on, 0/false/no/off
	kindEnum                      // one of values
	kindRetries                   // E2B_FC_START_RETRIES: off/false/no or 0-5
	kindAny                       // any value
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
	"MAX_STARTING_INSTANCES_SCOPE":    {kind: kindEnum, values: []string{"create", "vm", "restore"}},
	"E2B_MAX_INFLIGHT_CREATES":        {kind: kindInt},
	"E2B_START_SLOT_WAIT_MS":          {kind: kindInt},
	"E2B_SNAPSHOT_SLOT_SCOPE_VM":      {kind: kindOne},
	"E2B_CHECKPOINT_SLOT_AT_RESUME":   {kind: kindOne},
	// Start chain
	"E2B_FC_NETNS_EXEC_HELPER":    {kind: kindAny},
	"E2B_FC_PREPARE_VM":           {kind: kindTruthy},
	"E2B_FC_DIRECT_HELPER":        {kind: kindTruthy, needs: []string{"E2B_FC_PREPARE_VM"}},
	"E2B_FC_SLIM_MOUNT_NS":        {kind: kindOne},
	"E2B_FC_SPAWNER":              {kind: kindInt},
	"E2B_FC_START_RETRIES":        {kind: kindRetries},
	"E2B_FC_EXIT_NETPOLL":         {kind: kindOne},
	"SOCKET_WAIT_MODE":            {kind: kindEnum, values: []string{"inotify", "poll", "polling"}},
	"SOCKET_WAIT_TIMEOUT_SECONDS": {kind: kindInt},
	// Network slots and firewall (the pool sizes are parsed, and refused,
	// with the rest of the configuration)
	"E2B_NETWORK_POOL_QUIET_MS":     {kind: kindInt},
	"E2B_SLOT_DISABLE_IPV6":         {kind: kindOne},
	"E2B_VETH_SINGLE_QUEUE":         {kind: kindOne},
	"E2B_TAP_HOLD":                  {kind: kindOne},
	"E2B_FW_PER_OP_CONN":            {kind: kindOne},
	"E2B_FW_ASYNC_CLOSE":            {kind: kindOne, needs: []string{"E2B_FW_PER_OP_CONN"}},
	"E2B_FW_KEEPER_CLOSE":           {kind: kindOne, needs: []string{"E2B_FW_PER_OP_CONN", "E2B_TAP_HOLD"}},
	"E2B_FW_STICKY_CONN":            {kind: kindOne, needs: []string{"E2B_FW_PER_OP_CONN"}},
	"E2B_FW_STICKY_CT_FLUSH":        {kind: kindOne, needs: []string{"E2B_FW_STICKY_CONN"}},
	"E2B_FW_CLOSE_GATE":             {kind: kindOne, needs: []string{"E2B_FW_PER_OP_CONN"}},
	"E2B_HARVEST_DENIED_SLOTS":      {kind: kindOne},
	"E2B_THROWAWAY_SLOT_RETURN_NOW": {kind: kindOne},
	// NBD rootfs
	"E2B_NBD_ASYNC_TEARDOWN":         {kind: kindOne},
	"E2B_NBD_SKIP_FLUSHBUF":          {kind: kindOne, needs: []string{"E2B_NBD_ASYNC_TEARDOWN"}},
	"E2B_NBD_DISCONNECT_SHARED_CONN": {kind: kindOne, needs: []string{"E2B_NBD_ASYNC_TEARDOWN"}},
	"E2B_NBD_CONNECT_OWN_CONN":       {kind: kindOne},
	"E2B_NBD_CONNECT_CONN_POOL":      {kind: kindOne, needs: []string{"E2B_NBD_CONNECT_OWN_CONN"}},
	"E2B_NBD_QUIET_DISCONNECT":       {kind: kindOne},
	"E2B_NBD_WRITE_BUF_POOL":         {kind: kindOne},
	"E2B_NBD_FAIL_FAST":              {kind: kindOne},
	"E2B_NBD_SOCK_SNDBUF":            {kind: kindInt},
	// Guest memory and the memfd export
	"E2B_UFFD_MINOR_MAX_STARTING":   {kind: kindInt},
	"E2B_MINOR_PREFETCH_MAX":        {kind: kindInt},
	"E2B_UFFD_PREFETCH_COPIERS":     {kind: kindInt},
	"E2B_PAGE_COPY_CGO":             {kind: kindOne},
	"E2B_NUMA_TEMPLATE_MIRROR":      {kind: kindOne},
	"E2B_NUMA_SPREAD_WORKERS":       {kind: kindOne},
	"E2B_KERNEL_HAS_UFFD_HASH_FIX":  {kind: kindOne},
	"E2B_MEMFD_COPY_PWRITE":         {kind: kindOne},
	"E2B_MEMFD_COPY_SPLICE":         {kind: kindOne},
	"E2B_MEMFD_COPY_SPLICE_MAX":     {kind: kindInt, needs: []string{"E2B_MEMFD_COPY_SPLICE"}},
	"E2B_SKIP_UNCHANGED_MAX_BLOCKS": {kind: kindInt},
	"E2B_CACHE_SKIP_FSYNC":          {kind: kindEnum, values: []string{"1", "async"}},
	"E2B_CACHE_META_SKIP_FSYNC":     {kind: kindOne},
	"E2B_FS_STORE_LINK":             {kind: kindOne},
	"E2B_FS_STORE_LINK_NO_SYNC":     {kind: kindOne, needs: []string{"E2B_FS_STORE_LINK"}},
	// Pause, checkpoint and resume
	"E2B_PAUSE_DEFER_FC_EXIT":          {kind: kindOne, needs: []string{"E2B_NBD_ASYNC_TEARDOWN"}},
	"E2B_PAUSE_DEFER_FC_EXIT_MIN":      {kind: kindInt, needs: []string{"E2B_PAUSE_DEFER_FC_EXIT"}},
	"E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS": {kind: kindInt, needs: []string{"E2B_PAUSE_DEFER_FC_EXIT"}},
	"E2B_INPLACE_CHECKPOINT":           {kind: kindOne},
	"E2B_INPLACE_SKIP_UNCHANGED":       {kind: kindOne},
	"E2B_INPLACE_SPLICE_UNBOUNDED":     {kind: kindOne, needs: []string{"E2B_MEMFD_COPY_SPLICE"}},
	"E2B_CHECKPOINT_EARLY_UPLOAD":      {kind: kindOne},
	"E2B_CHECKPOINT_EXPEDITE_EXPORT":   {kind: kindOne, needs: []string{"E2B_SKIP_UNCHANGED_MAX_BLOCKS"}},
	"E2B_INHERIT_PREFETCH":             {kind: kindEnum, values: []string{"checkpoint", "pause", "all"}},
	"E2B_HARVEST_MAX_CONCURRENT":       {kind: kindInt},
	"E2B_HARVEST_RELEASE_BEFORE_REAP":  {kind: kindOne},
	"E2B_HARVEST_FAULT_ONLY":           {kind: kindOne},
	// Read by Firecracker
	"FC_SNAPSHOT_SKIP_FSYNC": {kind: kindOne},
	"FC_PREGROW_STACK_KB":    {kind: kindInt},
	// Tracing
	"PERF_TRACE":         {kind: kindTruthy},
	"PERF_TRACE_VERBOSE": {kind: kindOne},
	// Feature flags without LaunchDarkly
	"E2B_FF_OVERRIDES":                     {kind: kindAny},
	"E2B_FF_OVERRIDES_FILE":                {kind: kindAny},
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

// otherE2BVariables are E2B_ variables that are not switches of the
// orchestrator: set by it for its helpers, read by tools and tests, or by
// other services. They are neither checked nor reported.
var otherE2BVariables = []string{
	"E2B_FC_SPAWNER_SERVE", "E2B_FC_NETNS_FD", "E2B_FC_MOUNT_PRIVATE", "E2B_FC_START_SCRIPT_DIAG",
	"E2B_DEBUG", "E2B_API_KEY", "E2B_DOMAIN", "E2B_BENCH_FDS", "E2B_CHRONY_PHC", "E2B_ID_LIKE",
	"E2B_LIVE_S3_BUCKET", "E2B_LIVE_S3_LARGE_MB", "E2B_UFFD_KERNEL_SEMANTICS",
	"E2B_WP_HANDLERS", "E2B_WP_PAGES", "E2B_WP_ROUNDS", "E2B_USE_HUGE_PAGES",
}

var truthyOn, truthyOff = []string{"1", "true", "yes", "on"}, []string{"0", "false", "no", "off"}

// switchOn reports whether a switch with the given value is on, as the code
// reading it takes it.
func switchOn(name, value string) bool {
	spec := switchSpecs[name]
	v := strings.ToLower(strings.TrimSpace(value))
	switch spec.kind {
	case kindOne:
		return value == "1"
	case kindInt:
		n, err := strconv.Atoi(v)

		return err == nil && n > 0
	case kindTruthy:
		if name == "E2B_FC_PREPARE_VM" { // on unless turned off
			return !slices.Contains(truthyOff, v)
		}

		return slices.Contains(truthyOn, v)
	default:
		return v != ""
	}
}

// valueProblem says what is wrong with value for a switch of spec, or "".
func valueProblem(name, value string, spec switchSpec) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch spec.kind {
	case kindOne:
		if value != "1" && value != "0" && value != "" {
			return fmt.Sprintf("%s=%q: only 1 turns it on, so it is off", name, value)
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
	case kindRetries:
		if n, err := strconv.Atoi(v); (err != nil || n < 0 || n > 5) && !slices.Contains([]string{"off", "false", "no"}, v) {
			return fmt.Sprintf("%s=%q is neither 0 to 5 nor off/false/no", name, value)
		}
	case kindAny:
	}

	return ""
}

// checkSwitches returns, for the environment env (KEY=VALUE), the switches
// that are set as NAME=VALUE in name order, the problems (a value a switch
// does not take, a switch on without one it needs) and the E2B_ variables
// that are no switch, by name only.
func checkSwitches(env []string) (set, problems, unknown []string) {
	values := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, known := switchSpecs[k]; known {
			values[k] = v

			continue
		}
		if strings.HasPrefix(k, "E2B_") && !slices.Contains(otherE2BVariables, k) {
			unknown = append(unknown, k)
		}
	}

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

	return set, problems, unknown
}

// ReportSwitches checks and reports the switches of the process environment.
func ReportSwitches(ctx context.Context, meter metric.Meter) {
	set, problems, unknown := checkSwitches(os.Environ())
	for _, p := range problems {
		logger.L().Error(ctx, "switch misconfigured", zap.String("problem", p))
	}
	if len(unknown) > 0 {
		logger.L().Warn(ctx, "E2B_ variables that are no switch of the orchestrator; misspelled?", zap.Strings("names", unknown))
	}
	logger.L().Info(ctx, "effective switches", zap.Strings("set", set), zap.Int("problems", len(problems)))

	gauge, err := meter.Int64ObservableGauge("orchestrator.config.switch",
		metric.WithDescription("Switches set in the orchestrator's environment, 1 each, by name and value"))
	if err != nil {
		return
	}
	_, _ = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for _, kv := range set {
			name, value, _ := strings.Cut(kv, "=")
			if len(value) > 64 {
				value = value[:64]
			}
			o.ObserveInt64(gauge, 1, metric.WithAttributes(attribute.String("name", name), attribute.String("value", value)))
		}

		return nil
	}, gauge)
}
