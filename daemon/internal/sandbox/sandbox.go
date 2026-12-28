package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"
)

const (
	MaxTimeout     = 30 * time.Second
	MaxOutputBytes = 64 * 1024
	ModeBwrap      = "bwrap"
	ModeRestricted = "restricted"
)

// SanitizedEnv returns a minimal environment containing zero host secrets (Invariant 2)
// tailored for Windows, macOS, and Linux.
func SanitizedEnv() []string {
	switch goruntime.GOOS {
	case "windows":
		sysRoot := os.Getenv("SystemRoot")
		if strings.TrimSpace(sysRoot) == "" {
			sysRoot = os.Getenv("WINDIR")
		}
		if strings.TrimSpace(sysRoot) == "" {
			sysRoot = `C:\Windows`
		}
		env := []string{
			"SYSTEMROOT=" + sysRoot,
			"WINDIR=" + sysRoot,
			"COMSPEC=" + filepath.Join(sysRoot, "System32", "cmd.exe"),
			"PATHEXT=.COM;.EXE;.BAT;.CMD",
			"PATH=" + filepath.Join(sysRoot, "System32") + ";" + sysRoot,
			"TEMP=" + os.TempDir(),
			"TMP=" + os.TempDir(),
		}
		if profile := strings.TrimSpace(os.Getenv("USERPROFILE")); profile != "" {
			env = append(env, "USERPROFILE="+profile)
		}
		return env
	case "darwin":
		tmp := os.TempDir()
		return []string{
			"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
			"HOME=" + tmp,
			"TMPDIR=" + tmp,
			"LANG=C.UTF-8",
		}
	default:
		return []string{
			"PATH=/usr/bin:/bin",
			"HOME=/tmp",
			"TMPDIR=/tmp",
			"LANG=C.UTF-8",
		}
	}
}

type ExecRequest struct {
	WorkspacePath string
	Command       string
	Timeout       time.Duration
	AllowNetwork  bool
}

type ExecResult struct {
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	ExitCode        int    `json:"exit_code"`
	TimedOut        bool   `json:"timed_out"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	Mode            string `json:"mode"`
}

type ProbeResult struct {
	BwrapPath      string `json:"bwrap_path,omitempty"`
	BwrapAvailable bool   `json:"bwrap_available"`
	Mode           string `json:"mode"`
	Reason         string `json:"reason,omitempty"`
}

type backend interface {
	mode() string
	exec(ctx context.Context, req ExecRequest) (ExecResult, error)
}

type Runner struct {
	backend backend
	probe   ProbeResult
}

func (r *Runner) Mode() string {
	return r.backend.mode()
}

func (r *Runner) Probe() ProbeResult {
	return r.probe
}

func (r *Runner) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return ExecResult{}, errors.New("sandbox: workspace path is required")
	}
	absWS, err := filepath.Abs(req.WorkspacePath)
	if err != nil {
		return ExecResult{}, fmt.Errorf("sandbox: resolve workspace path: %w", err)
	}
	if err := os.MkdirAll(absWS, 0o750); err != nil {
		return ExecResult{}, fmt.Errorf("sandbox: ensure workspace dir: %w", err)
	}
	req.WorkspacePath = absWS

	timeout := req.Timeout
	if timeout <= 0 || timeout > MaxTimeout {
		timeout = MaxTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req.Timeout = timeout

	return r.backend.exec(execCtx, req)
}

// ProbeBwrap checks whether bubblewrap is installed and unprivileged user namespaces work.
func ProbeBwrap(ctx context.Context) ProbeResult {
	path, err := exec.LookPath("bwrap")
	if err != nil {
		return ProbeResult{
			BwrapAvailable: false,
			Mode:           ModeRestricted,
			Reason:         "bwrap binary not found in PATH",
		}
	}
	tmpWS, err := os.MkdirTemp("", "locus-bwrap-probe-*")
	if err != nil {
		return ProbeResult{
			BwrapPath:      path,
			BwrapAvailable: false,
			Mode:           ModeRestricted,
			Reason:         fmt.Sprintf("create probe workspace: %v", err),
		}
	}
	defer os.RemoveAll(tmpWS)

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	br := &BwrapRunner{bwrapPath: path}
	res, err := br.exec(probeCtx, ExecRequest{
		WorkspacePath: tmpWS,
		Command:       "echo bwrap_ok",
		Timeout:       5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "bwrap_ok") {
		reason := strings.TrimSpace(res.Stderr)
		if err != nil {
			reason = err.Error()
		}
		if reason == "" {
			reason = fmt.Sprintf("exit code %d", res.ExitCode)
		}
		return ProbeResult{
			BwrapPath:      path,
			BwrapAvailable: false,
			Mode:           ModeRestricted,
			Reason:         "bwrap probe failed: " + reason,
		}
	}
	return ProbeResult{
		BwrapPath:      path,
		BwrapAvailable: true,
		Mode:           ModeBwrap,
	}
}

// NewRunner probes bwrap at startup and falls back to RestrictedRunner with a warning if unavailable.
func NewRunner(ctx context.Context, logger *slog.Logger) (*Runner, ProbeResult) {
	probe := ProbeBwrap(ctx)
	if probe.BwrapAvailable {
		return &Runner{
			backend: &BwrapRunner{bwrapPath: probe.BwrapPath},
			probe:   probe,
		}, probe
	}
	if logger != nil {
		logger.Warn("bwrap unavailable; falling back to restricted subprocess runner", "reason", probe.Reason)
	}
	return &Runner{
		backend: &RestrictedRunner{},
		probe:   probe,
	}, probe
}

// NewRestrictedRunner constructs a Runner explicitly backed by RestrictedRunner (useful in tests).
func NewRestrictedRunner() *Runner {
	return &Runner{
		backend: &RestrictedRunner{},
		probe: ProbeResult{
			BwrapAvailable: false,
			Mode:           ModeRestricted,
			Reason:         "explicitly selected restricted runner",
		},
	}
}

// CheckSecretIsolation verifies that a canary secret present in the host process environment
// never leaks into sandboxed child processes.
func CheckSecretIsolation(ctx context.Context, r *Runner) error {
	const canaryKey = "LOCUS_DOCTOR_CANARY_SECRET"
	const canaryVal = "locus-isolation-canary-value-do-not-leak"

	prevVal, hadPrev := os.LookupEnv(canaryKey)
	if err := os.Setenv(canaryKey, canaryVal); err != nil {
		return fmt.Errorf("set canary env: %w", err)
	}
	defer func() {
		if hadPrev {
			_ = os.Setenv(canaryKey, prevVal)
		} else {
			_ = os.Unsetenv(canaryKey)
		}
	}()

	tmpWS, err := os.MkdirTemp("", "locus-iso-check-*")
	if err != nil {
		return fmt.Errorf("create isolation temp dir: %w", err)
	}
	defer os.RemoveAll(tmpWS)

	isoCmd := "env"
	if goruntime.GOOS == "windows" {
		isoCmd = "set"
	}
	res, err := r.Exec(ctx, ExecRequest{
		WorkspacePath: tmpWS,
		Command:       isoCmd,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("exec env in sandbox: %w", err)
	}
	if strings.Contains(res.Stdout, canaryVal) || strings.Contains(res.Stderr, canaryVal) ||
		strings.Contains(res.Stdout, canaryKey) {
		return errors.New("secret isolation violation: host canary leaked into sandbox environment")
	}
	return nil
}

// --- limitedBuffer ---

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	origLen := len(p)
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if len(p) > remaining {
		_, _ = l.buf.Write(p[:remaining])
		l.truncated = true
		return origLen, nil
	}
	_, _ = l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *limitedBuffer) Truncated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.truncated
}

// --- BwrapRunner ---

type BwrapRunner struct {
	bwrapPath string
}

func (b *BwrapRunner) mode() string { return ModeBwrap }

func (b *BwrapRunner) buildArgs(req ExecRequest) []string {
	args := []string{
		"--unshare-all",
		"--die-with-parent",
		"--clearenv",
		"--setenv", "PATH", "/usr/bin:/bin",
		"--setenv", "HOME", "/tmp",
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/lib", "/lib",
	}
	if _, err := os.Stat("/lib64"); err == nil {
		args = append(args, "--ro-bind", "/lib64", "/lib64")
	}
	args = append(args,
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", "/etc", "/etc",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	)
	if req.AllowNetwork {
		args = append(args, "--share-net")
	}
	args = append(args,
		"--bind", req.WorkspacePath, "/workspace",
		"--chdir", "/workspace",
		"/bin/sh", "-c", req.Command,
	)
	return args
}

func (b *BwrapRunner) exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	bin := b.bwrapPath
	if bin == "" {
		bin = "bwrap"
	}
	cmd := exec.CommandContext(ctx, bin, b.buildArgs(req)...)
	return runCommand(ctx, cmd, ModeBwrap)
}

// --- RestrictedRunner (fallback when userns is blocked) ---

type RestrictedRunner struct{}

func (r *RestrictedRunner) mode() string { return ModeRestricted }

var deniedCommands = map[string]bool{
	"sudo": true, "su": true, "mount": true, "umount": true,
	"chroot": true, "dd": true, "mkfs": true, "systemctl": true,
	"shutdown": true, "reboot": true, "passwd": true, "useradd": true,
	"userdel": true, "chown": true, "iptables": true, "nft": true,
	// Windows dangerous commands
	"runas": true, "format": true, "diskpart": true, "reg": true,
	"sc": true, "net": true, "netsh": true, "bcdedit": true,
	"takeown": true, "icacls": true,
}

var networkCommands = map[string]bool{
	"curl": true, "wget": true, "nc": true, "netcat": true,
	"ssh": true, "scp": true, "sftp": true, "socat": true, "telnet": true,
}

var allowedCommands = map[string]bool{
	"echo": true, "printf": true, "cat": true, "ls": true, "pwd": true,
	"env": true, "head": true, "tail": true, "tr": true, "grep": true,
	"egrep": true, "fgrep": true, "sed": true, "awk": true, "wc": true,
	"sort": true, "uniq": true, "cut": true, "tee": true, "cp": true,
	"mv": true, "mkdir": true, "rm": true, "touch": true, "chmod": true,
	"find": true, "xargs": true, "date": true, "basename": true, "dirname": true,
	"true": true, "false": true, "test": true, "[": true, "sleep": true,
	"stat": true, "diff": true, "sha256sum": true, "md5sum": true,
	"git": true, "go": true, "python3": true, "sh": true,
	// Cross-platform / Windows safe commands
	"dir": true, "type": true, "where": true, "set": true,
	"python": true, "py": true, "powershell": true, "cmd": true,
	// Network commands (separately gated by AllowNetwork).
	"curl": true, "wget": true, "nc": true, "netcat": true,
	"ssh": true, "scp": true, "sftp": true, "socat": true, "telnet": true,
}

func validateRestrictedCommand(command string, allowNetwork bool) error {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return errors.New("restricted runner: empty command")
	}
	segments := splitShellSegments(trimmed)
	for _, seg := range segments {
		fields := strings.Fields(seg)
		if len(fields) == 0 {
			continue
		}
		// Skip leading VAR=val assignments.
		idx := 0
		for idx < len(fields) && strings.Contains(fields[idx], "=") && !strings.HasPrefix(fields[idx], "=") {
			idx++
		}
		if idx >= len(fields) {
			continue
		}
		bin := filepath.Base(fields[idx])
		if goruntime.GOOS == "windows" {
			bin = strings.TrimSuffix(strings.ToLower(bin), ".exe")
		}
		if deniedCommands[bin] {
			return fmt.Errorf("restricted runner: command %q is denied", bin)
		}
		if networkCommands[bin] && !allowNetwork {
			return fmt.Errorf("restricted runner: network command %q blocked without allow_network", bin)
		}
		if !allowedCommands[bin] {
			return fmt.Errorf("restricted runner: command %q is not in allowlist", bin)
		}
	}
	return nil
}

func splitShellSegments(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ';' || c == '\n' || c == '|' || c == '&' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func (r *RestrictedRunner) exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if err := validateRestrictedCommand(req.Command, req.AllowNetwork); err != nil {
		return ExecResult{
			Stderr:   err.Error(),
			ExitCode: 126,
			Mode:     ModeRestricted,
		}, err
	}
	var cmd *exec.Cmd
	if goruntime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/C", req.Command)
	} else {
		wrapped := "ulimit -t 30 -f 65536 -n 256; " + req.Command
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", wrapped)
	}
	cmd.Dir = req.WorkspacePath
	return runCommand(ctx, cmd, ModeRestricted)
}

func runCommand(ctx context.Context, cmd *exec.Cmd, mode string) (ExecResult, error) {
	cmd.Env = SanitizedEnv()
	configureProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second

	stdoutBuf := newLimitedBuffer(MaxOutputBytes)
	stderrBuf := newLimitedBuffer(MaxOutputBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else if timedOut {
			exitCode = -1
		} else {
			return ExecResult{
				Stdout:          stdoutBuf.String(),
				Stderr:          stderrBuf.String(),
				ExitCode:        -1,
				TimedOut:        timedOut,
				StdoutTruncated: stdoutBuf.Truncated(),
				StderrTruncated: stderrBuf.Truncated(),
				Mode:            mode,
			}, runErr
		}
	}

	return ExecResult{
		Stdout:          stdoutBuf.String(),
		Stderr:          stderrBuf.String(),
		ExitCode:        exitCode,
		TimedOut:        timedOut,
		StdoutTruncated: stdoutBuf.Truncated(),
		StderrTruncated: stderrBuf.Truncated(),
		Mode:            mode,
	}, nil
}
