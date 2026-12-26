package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultDelegateTimeout = 30 * time.Second
	MaxDelegateTimeout     = 120 * time.Second
)

// DefaultAllowedCLIs lists coding CLIs allowed for outer-loop delegation by default.
var DefaultAllowedCLIs = []string{
	"codex",
	"claude",
	"gemini",
	"aider",
	"git",
}

type DelegateConfig struct {
	AllowedCLIs []string
	MaxTimeout  time.Duration
}

type DelegateRequest struct {
	WorkspacePath string
	CLI           string
	Args          []string
	Timeout       time.Duration
}

// DelegateRunner spawns external coding CLIs strictly with a stripped environment
// (Invariant 2: SECRET_ISOLATION), allowlist enforcement, timeout, and 64 KiB output cap.
type DelegateRunner struct {
	allowed map[string]bool
	maxDur  time.Duration
}

func NewDelegateRunner(cfg DelegateConfig) *DelegateRunner {
	list := cfg.AllowedCLIs
	if len(list) == 0 {
		list = DefaultAllowedCLIs
	}
	allowed := make(map[string]bool, len(list))
	for _, name := range list {
		name = strings.TrimSpace(filepath.Base(name))
		if name != "" {
			allowed[name] = true
		}
	}
	maxDur := cfg.MaxTimeout
	if maxDur <= 0 || maxDur > MaxDelegateTimeout {
		maxDur = DefaultDelegateTimeout
	}
	return &DelegateRunner{
		allowed: allowed,
		maxDur:  maxDur,
	}
}

func (d *DelegateRunner) Exec(ctx context.Context, req DelegateRequest) (ExecResult, error) {
	cliName := strings.TrimSpace(req.CLI)
	if cliName == "" {
		return ExecResult{}, errors.New("delegate.cli: cli executable name is required")
	}
	base := filepath.Base(cliName)
	if !d.allowed[base] {
		return ExecResult{}, fmt.Errorf("delegate.cli: %q is not in allowed CLI list", base)
	}
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return ExecResult{}, errors.New("delegate.cli: workspace path is required")
	}
	absWS, err := filepath.Abs(req.WorkspacePath)
	if err != nil {
		return ExecResult{}, fmt.Errorf("delegate.cli: resolve workspace: %w", err)
	}
	if err := os.MkdirAll(absWS, 0o750); err != nil {
		return ExecResult{}, fmt.Errorf("delegate.cli: ensure workspace: %w", err)
	}

	resolvedBin := cliName
	if !filepath.IsAbs(cliName) {
		p, err := exec.LookPath(cliName)
		if err != nil {
			return ExecResult{}, fmt.Errorf("delegate.cli: executable %q not found: %w", cliName, err)
		}
		resolvedBin = p
	}

	timeout := req.Timeout
	if timeout <= 0 || timeout > d.maxDur {
		timeout = d.maxDur
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, resolvedBin, req.Args...)
	cmd.Dir = absWS
	// runCommand unconditionally forces cmd.Env = SanitizedEnv() and 64 KiB output caps.
	return runCommand(execCtx, cmd, "delegate")
}
