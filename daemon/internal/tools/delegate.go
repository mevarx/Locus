package tools

import (
	"context"
	"errors"
	"strings"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

func RegisterDelegateTool(reg *runtime.Registry, runner *sandbox.DelegateRunner) {
	if runner == nil {
		runner = sandbox.NewDelegateRunner(sandbox.DelegateConfig{})
	}
	reg.Register(&delegateCLITool{runner: runner})
}

type delegateCLITool struct {
	runner *sandbox.DelegateRunner
}

func (t *delegateCLITool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "delegate.cli",
		SideEffect:    true,
		DefaultAction: policy.DecisionAsk,
	}
}

func (t *delegateCLITool) Description() string {
	return "Spawn an allowlisted external coding CLI in the bot workspace with a stripped environment (requires approval)."
}

func (t *delegateCLITool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	cli, _ := args["cli"].(string)
	if strings.TrimSpace(cli) == "" {
		return runtime.ToolOutput{}, errors.New("delegate.cli: missing required 'cli' executable name")
	}
	cliArgs := extractStringSlice(args["args"])
	res, err := t.runner.Exec(ctx, sandbox.DelegateRequest{
		WorkspacePath: bot.WorkspacePath,
		CLI:           cli,
		Args:          cliArgs,
	})
	if err != nil {
		return runtime.ToolOutput{
			Data: map[string]any{
				"stdout":           res.Stdout,
				"stderr":           res.Stderr,
				"exit_code":        res.ExitCode,
				"timed_out":        res.TimedOut,
				"stdout_truncated": res.StdoutTruncated,
				"stderr_truncated": res.StderrTruncated,
				"error":            err.Error(),
			},
		}, err
	}
	return runtime.ToolOutput{
		Data: map[string]any{
			"stdout":           res.Stdout,
			"stderr":           res.Stderr,
			"exit_code":        res.ExitCode,
			"timed_out":        res.TimedOut,
			"stdout_truncated": res.StdoutTruncated,
			"stderr_truncated": res.StderrTruncated,
			"mode":             res.Mode,
		},
	}, nil
}
