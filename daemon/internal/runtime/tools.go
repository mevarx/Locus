package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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

// DeferrableTool is implemented by tools (such as MCP tools) that may be
// hidden from the initial LLM prompt until revealed by tools.search.
type DeferrableTool interface {
	Deferred() bool
	ServerSummary() string
}

// LazyMCPEnabled reports whether deferred MCP tools should stay hidden from
// the initial LLM prompt until revealed via tools.search. Defaults to true;
// set LOCUS_MCP_LAZY=0 (or false/no/off) to restore eager schema injection.
func LazyMCPEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("LOCUS_MCP_LAZY")))
	switch v {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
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

func deferredServerKey(toolName string) string {
	if strings.HasPrefix(toolName, "mcp.") {
		rest := strings.TrimPrefix(toolName, "mcp.")
		if idx := strings.IndexByte(rest, '.'); idx > 0 {
			return rest[:idx]
		}
	}
	return "deferred"
}

func (r *Registry) deferredSearchDocs() []toolSearchDoc {
	r.mu.RLock()
	defer r.mu.RUnlock()
	docs := make([]toolSearchDoc, 0)
	for _, name := range r.order {
		t := r.tools[name]
		dt, ok := t.(DeferrableTool)
		if !ok || !dt.Deferred() {
			continue
		}
		docs = append(docs, buildToolSearchDoc(t))
	}
	return docs
}

// DescriptorsForTask returns the tool descriptors visible to the LLM for the current task.
// When lazy MCP discovery is enabled, deferred tools stay hidden until their canonical name
// is present in revealed (replayed from tools.search results). tools.search itself is only
// advertised when at least one deferred tool is registered and lazy mode is enabled.
func (r *Registry) DescriptorsForTask(revealed map[string]bool) []ToolDescriptor {
	lazy := LazyMCPEnabled()

	r.mu.RLock()
	defer r.mu.RUnlock()

	type serverInfo struct {
		count   int
		summary string
	}
	servers := make(map[string]*serverInfo)
	totalDeferred := 0
	if lazy {
		for _, name := range r.order {
			t := r.tools[name]
			dt, ok := t.(DeferrableTool)
			if !ok || !dt.Deferred() {
				continue
			}
			totalDeferred++
			key := deferredServerKey(name)
			info, exists := servers[key]
			if !exists {
				info = &serverInfo{}
				servers[key] = info
			}
			info.count++
			if info.summary == "" {
				info.summary = strings.TrimSpace(dt.ServerSummary())
			}
		}
	}

	var searchCatalogSuffix string
	if lazy && totalDeferred > 0 {
		keys := make([]string, 0, len(servers))
		for k := range servers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			info := servers[k]
			unit := "tools"
			if info.count == 1 {
				unit = "tool"
			}
			if info.summary != "" {
				parts = append(parts, fmt.Sprintf("%s (%d %s: %s)", k, info.count, unit, info.summary))
			} else {
				parts = append(parts, fmt.Sprintf("%s (%d %s)", k, info.count, unit))
			}
		}
		searchCatalogSuffix = " Available deferred MCP servers: " + strings.Join(parts, "; ") + "."
	}

	out := make([]ToolDescriptor, 0, len(r.order))
	for _, name := range r.order {
		if name == ToolSearchName && (!lazy || totalDeferred == 0) {
			continue
		}
		t := r.tools[name]
		if lazy {
			if dt, ok := t.(DeferrableTool); ok && dt.Deferred() && !revealed[name] {
				continue
			}
		}
		meta := t.Meta()
		description := t.Description()
		if name == ToolSearchName && searchCatalogSuffix != "" {
			description += searchCatalogSuffix
		}
		desc := ToolDescriptor{
			Name:        meta.Name,
			Description: description,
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
	r.Register(&workspaceEditTool{})
	r.Register(&workspaceListTool{})
	r.Register(newToolSearchTool(r))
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
	return "Read a file inside the bot workspace (supports optional 1-indexed start_line and end_line; capped at 64 KiB)."
}

func intArg(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func (w *workspaceReadTool) Execute(_ context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	rel, _ := args["path"].(string)
	target, err := resolveSafeWorkspacePath(bot.WorkspacePath, rel)
	if err != nil {
		return ToolOutput{}, err
	}
	startLine, hasStart := intArg(args, "start_line")
	endLine, hasEnd := intArg(args, "end_line")

	f, err := os.Open(target)
	if err != nil {
		return ToolOutput{}, err
	}
	defer f.Close()

	// Line-sliced read prevents huge files from wasting context tokens or RAM.
	if hasStart || hasEnd {
		if startLine < 1 {
			startLine = 1
		}
		if hasEnd && endLine < startLine {
			return ToolOutput{}, errors.New("workspace.read: end_line must be >= start_line")
		}
		raw, err := io.ReadAll(io.LimitReader(f, 4*1024*1024))
		if err != nil {
			return ToolOutput{}, err
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		totalLines := len(lines)
		if startLine > totalLines {
			return ToolOutput{Data: map[string]any{
				"path":        rel,
				"content":     "",
				"start_line":  startLine,
				"end_line":    totalLines,
				"total_lines": totalLines,
				"truncated":   false,
			}}, nil
		}
		actualEnd := totalLines
		if hasEnd && endLine < actualEnd {
			actualEnd = endLine
		}
		slice := strings.Join(lines[startLine-1:actualEnd], "\n")
		truncated := false
		if len(slice) > sandbox.MaxOutputBytes {
			slice = slice[:sandbox.MaxOutputBytes]
			truncated = true
		}
		return ToolOutput{Data: map[string]any{
			"path":        rel,
			"content":     slice,
			"start_line":  startLine,
			"end_line":    actualEnd,
			"total_lines": totalLines,
			"truncated":   truncated,
		}}, nil
	}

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

type workspaceEditTool struct{}

func (w *workspaceEditTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "workspace.edit",
		DefaultAction: policy.DecisionAllow,
	}
}

func (w *workspaceEditTool) Description() string {
	return "Replace exact text (old_text -> new_text) in a file inside the bot workspace without rewriting the entire file."
}

func (w *workspaceEditTool) Execute(_ context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	rel, _ := args["path"].(string)
	oldText, okOld := args["old_text"].(string)
	newText, okNew := args["new_text"].(string)
	if !okOld || oldText == "" {
		return ToolOutput{}, errors.New("workspace.edit: missing required non-empty 'old_text' string")
	}
	if !okNew {
		return ToolOutput{}, errors.New("workspace.edit: missing required 'new_text' string")
	}
	replaceAll, _ := args["replace_all"].(bool)

	target, err := resolveSafeWorkspacePath(bot.WorkspacePath, rel)
	if err != nil {
		return ToolOutput{}, err
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return ToolOutput{}, err
	}
	src := string(raw)
	count := strings.Count(src, oldText)
	if count == 0 {
		return ToolOutput{}, errors.New("workspace.edit: old_text not found in file")
	}
	if count > 1 && !replaceAll {
		return ToolOutput{}, fmt.Errorf("workspace.edit: old_text matched %d times; provide more surrounding context or set replace_all=true", count)
	}
	var updated string
	replaced := 1
	if replaceAll {
		updated = strings.ReplaceAll(src, oldText, newText)
		replaced = count
	} else {
		updated = strings.Replace(src, oldText, newText, 1)
	}
	if err := os.WriteFile(target, []byte(updated), 0o640); err != nil {
		return ToolOutput{}, err
	}
	return ToolOutput{Data: map[string]any{
		"path":         rel,
		"replacements": replaced,
	}}, nil
}

type workspaceListTool struct{}

func (w *workspaceListTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "workspace.list",
		ReadOnly:      true,
		DefaultAction: policy.DecisionAllow,
	}
}

func (w *workspaceListTool) Description() string {
	return "List directory entries inside the bot workspace (capped at 200 entries)."
}

func (w *workspaceListTool) Execute(_ context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	rel, _ := args["path"].(string)
	if strings.TrimSpace(rel) == "" {
		rel = "."
	}
	target, err := resolveSafeWorkspacePath(bot.WorkspacePath, rel)
	if err != nil {
		return ToolOutput{}, err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return ToolOutput{}, err
	}
	const maxEntries = 200
	truncated := len(entries) > maxEntries
	limit := len(entries)
	if truncated {
		limit = maxEntries
	}
	out := make([]map[string]any, 0, limit)
	for _, entry := range entries[:limit] {
		var size int64
		if info, iErr := entry.Info(); iErr == nil {
			size = info.Size()
		}
		out = append(out, map[string]any{
			"name":       entry.Name(),
			"is_dir":     entry.IsDir(),
			"size_bytes": size,
		})
	}
	return ToolOutput{Data: map[string]any{
		"path":      rel,
		"entries":   out,
		"truncated": truncated,
	}}, nil
}
