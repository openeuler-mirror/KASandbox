package stratovirt

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
)

func TestDefaultKernelArgsUsesSerialConsoleForVirt(t *testing.T) {
	t.Parallel()

	args := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{KernelLogs: true})

	expectedConsole := "ttyAMA0"
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
		expectedConsole = "ttyS0"
	}

	assert.Equal(t, expectedConsole, args["console"])
	assert.Equal(t, "5", args["loglevel"])
	_, hasQuiet := args["quiet"]
	assert.False(t, hasQuiet)
	_, hasPCIOff := args["pci"]
	assert.False(t, hasPCIOff)
}

func TestLinuxNetdevArg(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "tap,id=netdev,ifname=tap0", linuxNetdevArg("tap0", 0))
	assert.Equal(t, "tap,id=netdev,fd=4", linuxNetdevArg("tap0", 4))
}
