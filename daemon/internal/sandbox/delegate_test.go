package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDelegateRunnerSecretIsolationAllowlistAndTimeout(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	binDir := t.TempDir()

	// Create a mock CLI script that prints env and args.
	mockCLI := filepath.Join(binDir, "mockcli")
	script := "#!/bin/sh\necho ARGS=$@\nenv\n"
	if err := os.WriteFile(mockCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("write mockcli: %v", err)
	}

	// Host secret must NEVER reach delegated CLI.
	t.Setenv("LLM_API_KEY", "delegate-canary-secret-xyz")
	t.Setenv("GITHUB_TOKEN", "ghp_delegate_canary")

	// 1. Disallowed CLI rejected.
	d := NewDelegateRunner(DelegateConfig{AllowedCLIs: []string{"mockcli"}, MaxTimeout: 5 * time.Second})
	if _, err := d.Exec(ctx, DelegateRequest{WorkspacePath: ws, CLI: "sh", Args: []string{"-c", "id"}}); err == nil {
		t.Fatalf("expected non-allowlisted CLI to be rejected")
	}

	// 2. Allowed CLI runs with stripped env and captures stdout.
	res, err := d.Exec(ctx, DelegateRequest{
		WorkspacePath: ws,
		CLI:           mockCLI,
		Args:          []string{"--task", "fix"},
	})
	if err != nil {
		t.Fatalf("DelegateRunner Exec: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ARGS=--task fix") {
		t.Fatalf("unexpected delegate output: %+v", res)
	}
	if strings.Contains(res.Stdout, "delegate-canary-secret-xyz") || strings.Contains(res.Stdout, "ghp_delegate_canary") {
		t.Fatalf("SECRET_ISOLATION violated in delegate.cli: %q", res.Stdout)
	}

	// 3. Timeout kills slow CLI.
	slowCLI := filepath.Join(binDir, "slowcli")
	if err := os.WriteFile(slowCLI, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatalf("write slowcli: %v", err)
	}
	dSlow := NewDelegateRunner(DelegateConfig{AllowedCLIs: []string{"slowcli"}, MaxTimeout: 200 * time.Millisecond})
	res, err = dSlow.Exec(ctx, DelegateRequest{
		WorkspacePath: ws,
		CLI:           slowCLI,
		Timeout:       200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("slowcli unexpected err: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
}
