//go:build linux

package fc

import (
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
)

type KernelArgs map[string]string

// ParseCmdlineArgs parses a guest kernel command line fragment into key/value pairs.
func ParseCmdlineArgs(fragment string) (map[string]string, error) {
	return vmm.ParseCmdlineArgs(fragment)
}

// ValidateCmdlineArgs reports whether parsed guest kernel arguments may be applied to a boot.
func ValidateCmdlineArgs(args map[string]string) error {
	return vmm.ValidateCmdlineArgs(args)
}

// buildKernelArgs assembles the guest kernel command line for a boot.
//
// ipv4 is the pre-formatted `ip=` value; everything else is derived from options.
func buildKernelArgs(ipv4 string, options ProcessOptions) KernelArgs {
	args := KernelArgs{
		// Disable kernel logs for production to speed the FC operations
		// https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md#logging-and-performance
		"quiet":    "",
		"loglevel": "1",

		// Define kernel init path
		"init": options.InitScriptPath,

		// Networking IPv4 and IPv6
		"ip":            ipv4,
		"ipv6.disable":  "0",
		"ipv6.autoconf": "1",

		// Wait 1 second before exiting FC after panic or reboot
		"panic": "1",

		"reboot": "k",

		"rootflags": ext4RootFlags,
	}

	if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
		args["pci"] = "off"
		args["i8042.nokbd"] = ""
		args["i8042.noaux"] = ""
		args["random.trust_cpu"] = "on"
	}

	if options.KvmClock {
		args["clocksource"] = "kvm-clock"
	}

	if options.SystemdToKernelLogs {
		args["systemd.journald.forward_to_console"] = ""
	}

	if options.KernelLogs || options.SystemdToKernelLogs {
		// Forward kernel logs to the ttyS0, which will be picked up by the stdout of FC process
		delete(args, "quiet")
		args["console"] = "ttyS0"
		args["loglevel"] = "5" // KERN_NOTICE
	}

	// Applied last, and re-validated here rather than trusted. The boundary that reads the
	// flag validates too, but this is the only place the arguments actually reach a guest,
	// and a variant that got this far invalid must not be applied piecemeal — dropping the
	// whole overlay leaves the command line byte-identical to the default.
	if ValidateCmdlineArgs(options.CmdlineArgs) == nil {
		maps.Copy(args, options.CmdlineArgs)
	}

	return args
}

func (ka KernelArgs) String() string {
	args := make([]string, 0, len(ka))
	for k, v := range ka {
		if v == "" {
			args = append(args, k)
		} else {
			args = append(args, fmt.Sprintf("%s=%s", k, v))
		}
	}
	slices.Sort(args) // optional: for consistent output

	return strings.Join(args, " ")
}
