// Package runtimemode resolves how this orchestrator process runs: managed by
// systemd on a host (the default), the existing Kubernetes runtime type, or the
// agentpod shape.
//
// ORCHESTRATOR_TYPE is the single switch: only the exact value "agentpod"
// selects the agentpod NBD shape (kernel device allocation + backend
// identifier). "k8s" and "systemd" keep the original NBD behaviour, and every
// other value, including unset, defaults to "systemd".
package runtimemode

import (
	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

// Mode is the resolved runtime shape of this orchestrator.
type Mode int

const (
	// ModeSystemd is the host/systemd shape and the default for every
	// ORCHESTRATOR_TYPE value that is not "agentpod" or "k8s".
	ModeSystemd Mode = iota
	// ModeK8s is the existing Kubernetes runtime type. It keeps the original
	// NBD behaviour; the agentpod NBD shape is ModeAgentpod.
	ModeK8s
	// ModeAgentpod is the agentpod shape: the kernel allocates NBD devices
	// (IndexAny) and every connection carries a backend identifier.
	ModeAgentpod
)

// EnvVar is the environment variable that selects the shape.
const EnvVar = "ORCHESTRATOR_TYPE"

// Parse maps raw ORCHESTRATOR_TYPE to a Mode. It never fails.
func Parse(raw string) Mode {
	switch raw {
	case "agentpod":
		return ModeAgentpod
	case "k8s":
		return ModeK8s
	default:
		return ModeSystemd
	}
}

// Get returns the mode selected by the current environment. Callers that make
// long-lived decisions (NBD strategy) should read it once at startup and pass
// the Mode value down instead of calling Get again at run time.
func Get() Mode {
	return Parse(env.GetEnv(EnvVar, "systemd"))
}

// IsAgentpod reports whether the agentpod NBD shape is selected.
func (m Mode) IsAgentpod() bool {
	return m == ModeAgentpod
}

func (m Mode) String() string {
	switch m {
	case ModeAgentpod:
		return "agentpod"
	case ModeK8s:
		return "k8s"
	default:
		return "systemd"
	}
}
