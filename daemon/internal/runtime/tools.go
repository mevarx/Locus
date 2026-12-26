package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

type ToolOutput struct {
	Data             map[string]any   `json:"data"`
	Untrusted        bool             `json:"untrusted"`
	RequestTakeover  bool             `json:"request_takeover,omitempty"`
	TakeoverReason   string           `json:"takeover_reason,omitempty"`
	TakeoverURL      string           `json:"takeover_url,omitempty"`
	SecretFormID     string           `json:"secret_form_id,omitempty"`
	SecretFormLabel  string           `json:"secret_form_label,omitempty"`
	SecretFormFields []map[string]any `json:"secret_form_fields,omitempty"`
}

// SchemaProvider is optionally implemented by tools (such as MCP tools) that expose a JSON Schema for their arguments.
type SchemaProvider interface {
	InputSchema() any
}

type Tool interface {
	Meta() policy.ToolMeta
	Description() string
	Execute(ctx context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error)
}

type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
	order []string
}

func NewRegistry() *Registry {
	return &Registry{
		tools: make(map[string]Tool),
	}
}

func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := t.Meta().Name
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = t
}

// UnregisterPrefix removes all registered tools whose name starts with prefix.
func (r *Registry) UnregisterPrefix(prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	filtered := r.order[:0]
	for _, name := range r.order {
		if strings.HasPrefix(name, prefix) {
			delete(r.tools, name)
			continue
		}
		filtered = append(filtered, name)
	}
	r.order = filtered
}

func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) Descriptors() []ToolDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ToolDescriptor, 0, len(r.order))
	for _, name := range r.order {
		t := r.tools[name]
		meta := t.Meta()
		desc := ToolDescriptor{
			Name:        meta.Name,
			Description: t.Description(),
			SideEffect:  meta.SideEffect,
		}
		if sp, ok := t.(SchemaProvider); ok {
			desc.InputSchema = sp.InputSchema()
		}
		out = append(out, desc)
	}
	return out
}

func RegisterBuiltinTools(r *Registry, runner *sandbox.Runner) {
	r.Register(&sandboxExecTool{runner: runner, forceNet: false})
	r.Register(&sandboxExecTool{runner: runner, forceNet: true})
	r.Register(&workspaceReadTool{})
	r.Register(&workspaceWriteTool{})
}

type sandboxExecTool struct {
	runner   *sandbox.Runner
	forceNet bool
}

func (t *sandboxExecTool) Meta() policy.ToolMeta {
	if t.forceNet {
		return policy.ToolMeta{
			Name:          "sandbox.exec_net",
			SideEffect:    true,
			DefaultAction: policy.DecisionAsk,
		}
	}
	return policy.ToolMeta{
		Name:          "sandbox.exec",
		SideEffect:    false,
		DefaultAction: policy.DecisionAllow,
	}
}

func (t *sandboxExecTool) Description() string {
	if t.forceNet {
		return "Execute a shell command in the Plane 1 sandbox with network access enabled (side-effect, requires approval)."
	}
	return "Execute a shell command in the Plane 1 bwrap sandbox mounted at /workspace."
}

func (t *sandboxExecTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	cmdStr, _ := args["command"].(string)
	if strings.TrimSpace(cmdStr) == "" {
		return ToolOutput{}, errors.New("sandbox.exec: missing required 'command' string")
	}
	allowNet := t.forceNet
	if !allowNet {
		if v, ok := args["allow_network"].(bool); ok {
			allowNet = v
		}
	}
	res, err := t.runner.Exec(ctx, sandbox.ExecRequest{
		WorkspacePath: bot.WorkspacePath,
		Command:       cmdStr,
		AllowNetwork:  allowNet,
	})
	if err != nil {
		return ToolOutput{Data: map[string]any{
			"stdout":           res.Stdout,
			"stderr":           res.Stderr,
			"exit_code":        res.ExitCode,
			"timed_out":        res.TimedOut,
			"stdout_truncated": res.StdoutTruncated,
			"stderr_truncated": res.StderrTruncated,
			"mode":             res.Mode,
			"error":            err.Error(),
		}}, err
	}
	return ToolOutput{Data: map[string]any{
		"stdout":           res.Stdout,
		"stderr":           res.Stderr,
		"exit_code":        res.ExitCode,
		"timed_out":        res.TimedOut,
		"stdout_truncated": res.StdoutTruncated,
		"stderr_truncated": res.StderrTruncated,
		"mode":             res.Mode,
	}}, nil
}

func resolveSafeWorkspacePath(workspacePath, rel string) (string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("absolute paths are not allowed; provide a workspace-relative path")
	}
	absWS, err := filepath.Abs(workspacePath)
	if err != nil {
		return "", err
	}
	absTarget := filepath.Clean(filepath.Join(absWS, rel))
	if absTarget != absWS && !strings.HasPrefix(absTarget, absWS+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace", rel)
	}
	return absTarget, nil
}

type workspaceReadTool struct{}

func (w *workspaceReadTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "workspace.read",
		ReadOnly:      true,
		DefaultAction: policy.DecisionAllow,
	}
}

func (w *workspaceReadTool) Description() string {
	return "Read a file inside the bot workspace (capped at 64 KiB)."
}

func (w *workspaceReadTool) Execute(_ context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	rel, _ := args["path"].(string)
	target, err := resolveSafeWorkspacePath(bot.WorkspacePath, rel)
	if err != nil {
		return ToolOutput{}, err
	}
	f, err := os.Open(target)
	if err != nil {
		return ToolOutput{}, err
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, sandbox.MaxOutputBytes+1))
	if err != nil {
		return ToolOutput{}, err
	}
	truncated := len(buf) > sandbox.MaxOutputBytes
	if truncated {
		buf = buf[:sandbox.MaxOutputBytes]
	}
	return ToolOutput{Data: map[string]any{
		"path":      rel,
		"content":   string(buf),
		"truncated": truncated,
	}}, nil
}

type workspaceWriteTool struct{}

func (w *workspaceWriteTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "workspace.write",
		DefaultAction: policy.DecisionAllow,
	}
}

func (w *workspaceWriteTool) Description() string {
	return "Write a file inside the bot workspace."
}

func (w *workspaceWriteTool) Execute(_ context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	rel, _ := args["path"].(string)
	content, ok := args["content"].(string)
	if !ok {
		return ToolOutput{}, errors.New("workspace.write: missing required 'content' string")
	}
	target, err := resolveSafeWorkspacePath(bot.WorkspacePath, rel)
	if err != nil {
		return ToolOutput{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return ToolOutput{}, err
	}
	if err := os.WriteFile(target, []byte(content), 0o640); err != nil {
		return ToolOutput{}, err
	}
	return ToolOutput{Data: map[string]any{
		"path":          rel,
		"bytes_written": len(content),
	}}, nil
}
