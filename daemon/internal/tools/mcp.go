package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPServerConfig configures an MCP server over either stdio or streamable HTTP.
type MCPServerConfig struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"` // "stdio" | "http"
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	Endpoint  string   `json:"endpoint,omitempty"`
}

// MCPManager owns live MCP client sessions and registers discovered tools
// into runtime.Registry so every call passes through the 3-layer governance pipeline.
type MCPManager struct {
	mu       sync.Mutex
	sessions []*mcp.ClientSession
}

func NewMCPManager() *MCPManager {
	return &MCPManager{}
}

func (m *MCPManager) Close() error {
	m.mu.Lock()
	sessions := m.sessions
	m.sessions = nil
	m.mu.Unlock()

	var errs []error
	for _, s := range sessions {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ConnectAndRegister connects to an MCP server, discovers its tools, wraps each one
// with deterministic Locus policy metadata, and registers it as `mcp.<server>.<tool>`.
func (m *MCPManager) ConnectAndRegister(ctx context.Context, cfg MCPServerConfig, reg *runtime.Registry) ([]string, error) {
	serverName := sanitizeToolSegment(cfg.Name)
	if serverName == "" {
		return nil, errors.New("mcp: server name is required")
	}

	var transport mcp.Transport
	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case "stdio":
		if strings.TrimSpace(cfg.Command) == "" {
			return nil, fmt.Errorf("mcp[%s]: command is required for stdio transport", serverName)
		}
		cmd := exec.Command(cfg.Command, cfg.Args...)
		// Invariant 2 (SECRET_ISOLATION): stdio MCP child processes inherit zero host secrets.
		cmd.Env = sandbox.SanitizedEnv()
		transport = &mcp.CommandTransport{Command: cmd}

	case "http", "streamable_http":
		if strings.TrimSpace(cfg.Endpoint) == "" {
			return nil, fmt.Errorf("mcp[%s]: endpoint is required for http transport", serverName)
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint:   strings.TrimSpace(cfg.Endpoint),
			HTTPClient: &http.Client{},
			MaxRetries: -1,
		}

	default:
		return nil, fmt.Errorf("mcp[%s]: unsupported transport %q (want stdio or http)", serverName, cfg.Transport)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "locusd", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("mcp[%s]: connect: %w", serverName, err)
	}

	listRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		_ = session.Close()
		return nil, fmt.Errorf("mcp[%s]: list tools: %w", serverName, err)
	}

	m.mu.Lock()
	m.sessions = append(m.sessions, session)
	m.mu.Unlock()

	registered := make([]string, 0, len(listRes.Tools))
	for _, mt := range listRes.Tools {
		wrapped := &mcpToolWrapper{
			serverName: serverName,
			remoteName: mt.Name,
			locusName:  fmt.Sprintf("mcp.%s.%s", serverName, sanitizeToolSegment(mt.Name)),
			desc:       mt.Description,
			readOnly:   mt.Annotations != nil && mt.Annotations.ReadOnlyHint,
			session:    session,
		}
		reg.Register(wrapped)
		registered = append(registered, wrapped.locusName)
	}
	return registered, nil
}

type mcpToolWrapper struct {
	serverName string
	remoteName string
	locusName  string
	desc       string
	readOnly   bool
	session    *mcp.ClientSession
}

func (w *mcpToolWrapper) Meta() policy.ToolMeta {
	if w.readOnly {
		return policy.ToolMeta{
			Name:            w.locusName,
			SideEffect:      false,
			UntrustedSource: true, // External MCP responses always taint the task.
			ReadOnly:        true,
			DefaultAction:   policy.DecisionAllow,
		}
	}
	// Fail closed: any write, destructive, or unannotated MCP tool requires ASK approval.
	return policy.ToolMeta{
		Name:            w.locusName,
		SideEffect:      true,
		UntrustedSource: true,
		ReadOnly:        false,
		DefaultAction:   policy.DecisionAsk,
	}
}

func (w *mcpToolWrapper) Description() string {
	if strings.TrimSpace(w.desc) != "" {
		return fmt.Sprintf("[MCP:%s] %s", w.serverName, w.desc)
	}
	return fmt.Sprintf("[MCP:%s] %s", w.serverName, w.remoteName)
}

func (w *mcpToolWrapper) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	if args == nil {
		args = map[string]any{}
	}
	res, err := w.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      w.remoteName,
		Arguments: args,
	})
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, fmt.Errorf("mcp tool %s: %w", w.locusName, err)
	}

	texts := make([]string, 0, len(res.Content))
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			texts = append(texts, tc.Text)
		} else if b, err := json.Marshal(c); err == nil {
			texts = append(texts, string(b))
		}
	}
	data := map[string]any{
		"server":     w.serverName,
		"tool":       w.remoteName,
		"is_error":   res.IsError,
		"text":       strings.Join(texts, "\n"),
		"structured": res.StructuredContent,
	}
	if res.IsError {
		return runtime.ToolOutput{Data: data, Untrusted: true}, fmt.Errorf("mcp tool %s returned error: %s", w.locusName, strings.Join(texts, "\n"))
	}
	return runtime.ToolOutput{Data: data, Untrusted: true}, nil
}

func sanitizeToolSegment(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "_")
	s = strings.ReplaceAll(s, "/", "_")
	return s
}
