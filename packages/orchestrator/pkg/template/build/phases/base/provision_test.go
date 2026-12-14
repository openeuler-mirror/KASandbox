//go:build linux

package base

import (
	"bytes"
	"strings"
	"testing"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/template/build/writer"
)

// Provisioning must not decide the chrony time source: it runs on a build node,
// and the sandbox can cold-boot on a node with a different PHC situation. The
// baked config only includes what e2b-chrony-source writes at boot.
func TestProvisionScriptDefersChronySourceToBoot(t *testing.T) {
	t.Parallel()
	// E2B_CHRONY_PHC was the provision-time verdict the Alpine seccomp workaround
	// used to read. It no longer exists, and under `set -u` a leftover reference
	// is a hard provisioning failure on every distro, not just Alpine.
	for _, bad := range []string{"[ -e /dev/ptp0 ]", "refclock PHC", "E2B_CHRONY_PHC"} {
		if strings.Contains(provisionScriptFile, bad) {
			t.Errorf("provision.sh must not decide the time source (%q) — that happens at boot", bad)
		}
	}
	for _, want := range []string{
		`echo "include /run/chrony-e2b/source.conf"`,
		`echo "makestep 1.0 3"`,
	} {
		if !strings.Contains(provisionScriptFile, want) {
			t.Errorf("provision.sh missing chrony config line %q", want)
		}
	}
}

func TestStratoVirtLogStripWriterFeedsPrefixFilteredWriter(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	filtered := &writer.PrefixFilteredWriter{
		Writer:       &out,
		PrefixFilter: provisionLogPrefix,
	}
	w := &stratovirtLogStripWriter{dst: filtered}

	chunks := []string{
		"2026-12-14T16:00:00: [123][456][serial.rs:10]:INFO: kernel boot line\n",
		"2026-12-14T16:00:01: [123][456][serial.rs:10]:INFO: [ext",
		"ernal] starting provision\n",
		"[external] already stripped\n",
		"2026-12-14T16:00:02: [123][456][serial.rs:10]:INFO: [external] trailing without newline",
	}
	for _, chunk := range chunks {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("Write(%q) error = %v", chunk, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	want := "starting provision\nalready stripped\ntrailing without newline\n"
	if got := out.String(); got != want {
		t.Fatalf("filtered output = %q, want %q", got, want)
	}
}
