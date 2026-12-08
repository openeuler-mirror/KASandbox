package commands

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"go.uber.org/zap/zapcore"

	"github.com/e2b-dev/infra/packages/orchestrator/internal/proxy"
	"github.com/e2b-dev/infra/packages/orchestrator/internal/template/build/sandboxtools"
	"github.com/e2b-dev/infra/packages/orchestrator/internal/template/metadata"
	templatemanager "github.com/e2b-dev/infra/packages/shared/pkg/grpc/template-manager"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

const defaultRelativeToAbsoluteWorkdir = "/"

type Workdir struct{}

var _ Command = (*Workdir)(nil)

func (w *Workdir) Execute(
	ctx context.Context,
	logger logger.Logger,
	lvl zapcore.Level,
	proxy *proxy.SandboxProxy,
	sandboxID string,
	prefix string,
	step *templatemanager.TemplateStep,
	cmdMetadata metadata.Context,
) (metadata.Context, error) {
	args := step.GetArgs()
	// args: [path]
	if len(args) < 1 || args[0] == "" {
		return metadata.Context{}, fmt.Errorf("WORKDIR requires a non-empty path argument")
	}

	workDir := defaultRelativeToAbsoluteWorkdir
	if cmdMetadata.WorkDir != nil {
		workDir = *cmdMetadata.WorkDir
	}

	workdirArg := args[0]
	if !filepath.IsAbs(workdirArg) {
		workdirArg = filepath.Join(workDir, workdirArg)
	}

	err := sandboxtools.RunCommandWithLogger(
		ctx,
		proxy,
		logger,
		lvl,
		prefix,
		sandboxID,
		createWorkdirCommand(workdirArg, cmdMetadata.User),
		metadata.Context{
			User:    "root",
			OsType:  cmdMetadata.OsType,
			EnvVars: cmdMetadata.EnvVars,
			// Workdir can't be set here to not error when current workdir is deleted
		},
	)
	if err != nil {
		return metadata.Context{}, fmt.Errorf("failed to create workdir %q: %w", workdirArg, err)
	}

	return saveWorkdirMeta(ctx, proxy, sandboxID, cmdMetadata, workdirArg)
}

func saveWorkdirMeta(
	ctx context.Context,
	proxy *proxy.SandboxProxy,
	sandboxID string,
	cmdMetadata metadata.Context,
	workdir string,
) (m metadata.Context, e error) {
	var outputErr error
	err := sandboxtools.RunCommandWithOutput(
		ctx,
		proxy,
		sandboxID,
		workdirPathCommand(workdir),
		metadata.Context{
			User:    "root",
			OsType:  cmdMetadata.OsType,
			EnvVars: cmdMetadata.EnvVars,
			// Workdir can't be set here to not error when current workdir is deleted
		},
		func(stdout, stderr string) {
			if stderr != "" {
				outputErr = fmt.Errorf("error getting absolute path of workdir: %s", stderr)

				return
			}
			workdir = strings.TrimSpace(stdout)
		},
	)
	if outputErr != nil {
		return metadata.Context{}, outputErr
	}

	if err != nil {
		return metadata.Context{}, fmt.Errorf("failed to save workdir %s: %w", workdir, err)
	}

	cmdMetadata.WorkDir = &workdir

	return cmdMetadata, nil
}
