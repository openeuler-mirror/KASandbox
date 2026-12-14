package nbd

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/netlink"
)

const (
	// indexAnyConnectAttempts bounds the retry loop when the kernel allocates
	// devices (agentpod shape). The original shapes keep their unbounded retry loop.
	indexAnyConnectAttempts = 20
	// indexAnyBaseBackoff is the first retry delay; it doubles per attempt up
	// to indexAnyMaxBackoff.
	indexAnyBaseBackoff = 25 * time.Millisecond
	indexAnyMaxBackoff  = time.Second

	// NBD_ATTR_BACKEND_IDENTIFIER was added in Linux 5.13. Older kernels ignore
	// the unknown attribute, so Connect succeeds without creating
	// /sys/block/nbdX/backend and the connection cannot be attributed.
	backendIdentifierMinKernelMajor = 5
	backendIdentifierMinKernelMinor = 13

	kernelReleasePath = "/proc/sys/kernel/osrelease"
)

// ErrNoFreeNBD is returned when the kernel cannot allocate an NBD device (or
// when the allocated device could not be verified) after the retry budget.
var ErrNoFreeNBD = errors.New("no free nbd device")

// indexAnyBackoff returns the retry delay for an attempt (1-based).
func indexAnyBackoff(attempt int) time.Duration {
	delay := indexAnyBaseBackoff
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= indexAnyMaxBackoff {
			return indexAnyMaxBackoff
		}
	}

	return delay
}

// BackendOwner is implemented by allocators that attribute every connection
// with a kernel backend identifier (the agentpod shape). The identifier is
// "<podUID>/<instanceID>/<connID>" and is exposed by the kernel at
// /sys/block/nbdX/backend while the device is connected.
type BackendOwner interface {
	BackendIdentifier(connectionID string) string
}

// nbdAttrBackendIdentifier is NBD_ATTR_BACKEND_IDENTIFIER from
// include/uapi/linux/nbd-netlink.h (attribute 10, stable kernel ABI).
//
// nbdnl's ConnectOption is a func over netlink.AttributeEncoder, so the extra
// attribute can be added without forking nbdnl. Kernels older than the
// attribute reject the connect (agentpod shape requires kernel >= 5.13).
const nbdAttrBackendIdentifier = 10

// withBackendIdentifier sets NBD_ATTR_BACKEND_IDENTIFIER. The kernel exposes
// the value as /sys/block/nbdX/backend while the device is connected.
// nla_put_string includes the trailing NUL, so mirror that.
func withBackendIdentifier(identifier string) nbdnl.ConnectOption {
	return func(e *netlink.AttributeEncoder) {
		e.Bytes(nbdAttrBackendIdentifier, append([]byte(identifier), 0))
	}
}

// backendIdentifierPath returns the sysfs attribute the kernel creates for a
// connected device that was configured with NBD_ATTR_BACKEND_IDENTIFIER.
func backendIdentifierPath(index uint32) string {
	return fmt.Sprintf("%s/nbd%d/backend", sysBlockDir, index)
}

// readBackendIdentifier reads /sys/block/nbdX/backend. The kernel appends a
// newline, so the value is trimmed before comparison.
func readBackendIdentifier(index uint32) (string, error) {
	data, err := os.ReadFile(backendIdentifierPath(index))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

// newConnectionID returns a random identifier for one NBD connection. The
// connection ID makes a backend identifier unique per connection, so closing a
// stale connection can never match a newer one from the same Pod.
func newConnectionID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// crypto/rand does not fail on Linux; keep a deterministic fallback so
		// a failure cannot make connection IDs empty.
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}

	return hex.EncodeToString(buf[:])
}

// CheckBackendIdentifierSupport fails when the running kernel predates
// NBD_ATTR_BACKEND_IDENTIFIER. The agentpod shape calls it at startup so that an
// unsupported kernel is a clear startup failure instead of a retry loop that
// connects devices which can never be attributed or reclaimed.
func CheckBackendIdentifierSupport() error {
	release, err := os.ReadFile(kernelReleasePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", kernelReleasePath, err)
	}

	return checkKernelRelease(strings.TrimSpace(string(release)))
}

func checkKernelRelease(release string) error {
	major, minor, ok := parseKernelVersion(release)
	if !ok {
		return fmt.Errorf("cannot parse kernel release %q", release)
	}

	if major < backendIdentifierMinKernelMajor ||
		(major == backendIdentifierMinKernelMajor && minor < backendIdentifierMinKernelMinor) {
		return fmt.Errorf("kernel %s is older than %d.%d, which added NBD_ATTR_BACKEND_IDENTIFIER",
			release, backendIdentifierMinKernelMajor, backendIdentifierMinKernelMinor)
	}

	return nil
}

func parseKernelVersion(release string) (major, minor int, ok bool) {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}

	major, ok = leadingInt(parts[0])
	if !ok {
		return 0, 0, false
	}

	minor, ok = leadingInt(parts[1])
	if !ok {
		return 0, 0, false
	}

	return major, minor, true
}

// leadingInt parses the digits a distro kernel appends suffixes to, e.g. the
// "10" in "5.10.0-26-amd64" or the "8" in "6.8.0-1018-aws".
func leadingInt(s string) (int, bool) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}

	value, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0, false
	}

	return value, true
}

// indexAnyDeviceFree reports whether the kernel has fully released nbdX: the
// device is no longer connected and the backend identifier disappeared.
func indexAnyDeviceFree(index uint32) (bool, error) {
	connected, err := isDeviceConnectedIn(sysBlockDir, index)
	if err != nil {
		return false, err
	}
	if connected {
		return false, nil
	}

	if _, err := os.Stat(backendIdentifierPath(index)); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}

	return true, nil
}
