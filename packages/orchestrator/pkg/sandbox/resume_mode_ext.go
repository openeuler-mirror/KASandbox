package sandbox

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// resumeMemoryModeCounter counts the resumes by how their guest memory is
// backed, so that a node that quietly runs on another path than its flags
// ask for (the kernel check fails, the Firecracker lacks the memfd backend,
// too many resumes in flight for uffd-minor) shows it.
var resumeMemoryModeCounter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox").
	Int64Counter("orchestrator.resume.memory_mode",
		metric.WithDescription("Resumes by guest memory backing: mode memfd-minor, memfd-copy or private, and why")))

// resumeMemoryMode names the backing resumeMemfd chose, and why: mode is
// memfd-minor, memfd-copy or private; reason says why a resume is not on
// memfd-minor: "flags" (not asked for), "minor-busy" (uffd-minor asked for,
// too many resumes in flight), or, for private memory asked to be shared,
// "kernel" or "firecracker".
func resumeMemoryMode(memfd, wantMinor, minor bool, privateBecause string) (mode, reason string) {
	switch {
	case minor:
		return "memfd-minor", ""
	case memfd && wantMinor:
		return "memfd-copy", "minor-busy"
	case memfd:
		return "memfd-copy", "flags"
	default:
		return "private", privateBecause
	}
}

func countResumeMemoryMode(ctx context.Context, memfd, wantMinor, minor bool, privateBecause string) {
	mode, reason := resumeMemoryMode(memfd, wantMinor, minor, privateBecause)
	resumeMemoryModeCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("mode", mode), attribute.String("reason", reason)))
}
