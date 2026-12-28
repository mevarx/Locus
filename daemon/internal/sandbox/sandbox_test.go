package sandbox

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
)

func TestBwrapProbeAndIsolation(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("bwrap is Linux-only")
	}
	ctx := context.Background()
	runner, probe := NewRunner(ctx, nil)
	if !probe.BwrapAvailable || runner.Mode() != ModeBwrap {
		t.Fatalf("expected bwrap to be available on this host, got probe=%+v", probe)
	}

	// Secret isolation check with canary in host env.
	t.Setenv("LLM_API_KEY", "super-secret-canary-123")
	ws := t.TempDir()
	res, err := runner.Exec(ctx, ExecRequest{
		WorkspacePath: ws,
		Command:       "echo ok > /workspace/hello.txt && cat /workspace/hello.txt && env",
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", res.ExitCode, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "ok") {
		t.Fatalf("expected stdout to contain ok, got %q", res.Stdout)
	}
	if strings.Contains(res.Stdout, "super-secret-canary-123") || strings.Contains(res.Stdout, "LLM_API_KEY") {
		t.Fatalf("SECRET_ISOLATION violated: host env leaked into bwrap: %q", res.Stdout)
	}
	data, err := os.ReadFile(filepath.Join(ws, "hello.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("expected workspace bind file hello.txt='ok', got %q err=%v", string(data), err)
	}

	if err := CheckSecretIsolation(ctx, runner); err != nil {
		t.Fatalf("CheckSecretIsolation failed: %v", err)
	}
}

func TestBwrapOutputTruncationAndTimeout(t *testing.T) {
	ctx := context.Background()
	runner, probe := NewRunner(ctx, nil)
	if !probe.BwrapAvailable {
		t.Skip("bwrap unavailable")
	}

	ws := t.TempDir()
	// 64 KiB cap test.
	res, err := runner.Exec(ctx, ExecRequest{
		WorkspacePath: ws,
		Command:       `head -c 200000 /dev/zero | tr '\0' 'A'`,
	})
	if err != nil {
		t.Fatalf("truncation Exec: %v", err)
	}
	if len(res.Stdout) != MaxOutputBytes || !res.StdoutTruncated {
		t.Fatalf("expected stdout capped at %d with truncated=true, got len=%d truncated=%v", MaxOutputBytes, len(res.Stdout), res.StdoutTruncated)
	}

	// Timeout enforcement test.
	res, err = runner.Exec(ctx, ExecRequest{
		WorkspacePath: ws,
		Command:       "sleep 5",
		Timeout:       200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("timeout Exec returned unexpected error: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
}

func TestRestrictedRunnerAllowlistAndSecretIsolation(t *testing.T) {
	ctx := context.Background()
	runner := NewRestrictedRunner()
	ws := t.TempDir()
	t.Setenv("LLM_API_KEY", "restricted-secret-canary")

	// Denied command rejected.
	if _, err := runner.Exec(ctx, ExecRequest{
		WorkspacePath: ws,
		Command:       "sudo id",
	}); err == nil {
		t.Fatalf("expected sudo to be rejected by RestrictedRunner")
	}

	// Network command rejected when AllowNetwork is false.
	if _, err := runner.Exec(ctx, ExecRequest{
		WorkspacePath: ws,
		Command:       "curl https://example.com",
		AllowNetwork:  false,
	}); err == nil {
		t.Fatalf("expected curl to be rejected without AllowNetwork")
	}

	// Allowed command succeeds and sees no host secrets.
	echoEnvCmd := "echo ok && env"
	if goruntime.GOOS == "windows" {
		echoEnvCmd = "echo ok && set"
	}
	res, err := runner.Exec(ctx, ExecRequest{
		WorkspacePath: ws,
		Command:       echoEnvCmd,
	})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "ok") {
		t.Fatalf("expected restricted echo ok to succeed, got res=%+v err=%v", res, err)
	}
	if strings.Contains(res.Stdout, "restricted-secret-canary") {
		t.Fatalf("SECRET_ISOLATION violated in RestrictedRunner")
	}
}
