package vmm

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// reservedCmdlineParams are the parameters the orchestrator sets itself and whose values the
// rest of the system depends on: the init binary, the root device and its mount flags, the
// guest's network configuration, the clocksource, and the console/verbosity settings that the
// log-capture options drive.
//
// A caller-supplied fragment may not set them. Not because the operator is untrusted — these
// come from an operator-set flag, not from a sandbox — but because overriding one produces a
// sandbox that fails indistinguishably from an orchestrator bug: a guest that never boots, has
// no network, writes its console where nobody reads it, or whose clock jumps after a resume.
// Everything outside this set is guest-kernel tuning the guest alone lives with.
var reservedCmdlineParams = map[string]struct{}{
	"init":        {},
	"clocksource": {},
	"root":        {},
	"ip":          {},
	"console":     {},
	"rootflags":   {},
	"panic":       {},
	"reboot":      {},
	"loglevel":    {},
	"quiet":       {},
}

// ParseCmdlineArgs parses a guest kernel command line fragment the way the kernel itself does:
// parameters separated by whitespace, each split at its FIRST '=' into a name and a value, and
// a parameter with no '=' carrying an empty value.
//
// Parsing a fragment rather than accepting a structured map is what makes the reserved-name
// check below sound. A name here can never contain whitespace or '=', because those are the
// delimiters that produced it — so one entry cannot smuggle a second parameter past the check.
// A map of names to values has no such guarantee: {"init=/evil": ""} is a single entry whose
// name is not "init", and renders as a complete parameter of its own.
func ParseCmdlineArgs(fragment string) (map[string]string, error) {
	fields := strings.Fields(fragment)
	if len(fields) == 0 {
		return nil, nil
	}

	args := make(map[string]string, len(fields))
	for _, f := range fields {
		name, value, _ := strings.Cut(f, "=")
		if name == "" {
			return nil, fmt.Errorf("guest kernel cmdline parameter %q has an empty name", f)
		}

		args[name] = value
	}

	return args, nil
}

// ValidateCmdlineArgs reports whether parsed guest kernel arguments may be applied to a boot.
//
// Rejection is all-or-nothing on purpose. Dropping only the offending parameter would boot a
// command line nobody specified — neither what the operator asked for nor today's default —
// which is the hardest kind of configuration bug to reason about. A rejected fragment falls
// back to the default command line, a state that has been running in production all along.
func ValidateCmdlineArgs(args map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if _, reserved := reservedCmdlineParams[name]; reserved {
			return fmt.Errorf("guest kernel cmdline parameter %q is reserved by the orchestrator", name)
		}
	}

	return nil
}
