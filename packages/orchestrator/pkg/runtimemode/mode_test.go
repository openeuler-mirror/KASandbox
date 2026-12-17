package runtimemode

import "testing"

func TestParse(t *testing.T) {
	t.Parallel()

	cases := map[string]Mode{
		"agentpod":  ModeAgentpod,
		"k8s":       ModeK8s,
		"systemd":   ModeSystemd,
		"":          ModeSystemd,
		"nomad":     ModeSystemd,
		"K8S":       ModeSystemd,
		"K8s":       ModeSystemd,
		"Agentpod":  ModeSystemd,
		" k8s":      ModeSystemd,
		"k8s ":      ModeSystemd,
		"agentpod ": ModeSystemd,
		"docker":    ModeSystemd,
	}

	for raw, want := range cases {
		if got := Parse(raw); got != want {
			t.Fatalf("Parse(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestModeString(t *testing.T) {
	t.Parallel()

	if got := ModeSystemd.String(); got != "systemd" {
		t.Fatalf("ModeSystemd.String() = %q", got)
	}
	if got := ModeK8s.String(); got != "k8s" {
		t.Fatalf("ModeK8s.String() = %q", got)
	}
	if got := ModeAgentpod.String(); got != "agentpod" {
		t.Fatalf("ModeAgentpod.String() = %q", got)
	}
	if !ModeAgentpod.IsAgentpod() || ModeK8s.IsAgentpod() || ModeSystemd.IsAgentpod() {
		t.Fatal("IsAgentpod must only be true for ModeAgentpod")
	}
}
