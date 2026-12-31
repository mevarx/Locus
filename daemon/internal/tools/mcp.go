package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPServerConfig configures an MCP server over either stdio or streamable HTTP.
// Secret fields (APIKey, BearerToken, Headers) are never persisted in status responses or logs.
type MCPServerConfig struct {
	Name           string            `json:"name"`
	Transport      string            `json:"transport"` // "stdio" | "http"
	Primary        bool              `json:"primary,omitempty"`
	Summary        string            `json:"summary,omitempty"`
	Eager          bool              `json:"eager,omitempty"`
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Endpoint       string            `json:"endpoint,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	APIKeyHeader   string            `json:"api_key_header,omitempty"`
	APIKey         string            `json:"api_key,omitempty"`
	APIKeyVaultKey string            `json:"api_key_vault_key,omitempty"`
	APIKeyEnv      string            `json:"api_key_env,omitempty"`
	BearerToken    string            `json:"bearer_token,omitempty"`
}

// MCPServerStatus is a secret-free view of a configured MCP server and its discovered tools.
type MCPServerStatus struct {
	Name       string    `json:"name"`
	Transport  string    `json:"transport"`
	Endpoint   string    `json:"endpoint,omitempty"`
	Primary    bool      `json:"primary"`
	Connected  bool      `json:"connected"`
	ToolCount  int       `json:"tool_count"`
	Tools      []string  `json:"tools,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
	LastSyncAt time.Time `json:"last_sync_at,omitempty"`
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range rt.headers {
		if strings.TrimSpace(k) != "" && v != "" {
			clone.Header.Set(k, v)
		}
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// MCPManager owns live MCP client sessions and registers discovered tools
// into runtime.Registry so every call passes through the 3-layer governance pipeline.
type MCPManager struct {
	mu             sync.Mutex
	secretResolver func(name string) (string, error)
	configs        map[string]MCPServerConfig
	sessions       map[string]*mcp.ClientSession
	statuses       map[string]MCPServerStatus
	order          []string
}

func NewMCPManager() *MCPManager {
	return &MCPManager{
		configs:  make(map[string]MCPServerConfig),
		sessions: make(map[string]*mcp.ClientSession),
		statuses: make(map[string]MCPServerStatus),
	}
}

// SetSecretResolver configures vault-backed secret lookup used exclusively inside locusd
// to inject MCP gateway auth headers (Invariant 2: SECRET_ISOLATION).
func (m *MCPManager) SetSecretResolver(fn func(name string) (string, error)) {
	m.mu.Lock()
	m.secretResolver = fn
	m.mu.Unlock()
}

// TrackConfig records an MCP server config so Status and Refresh can report and retry it
// even if the server was unreachable during daemon startup.
func (m *MCPManager) TrackConfig(cfg MCPServerConfig) {
	serverName := sanitizeToolSegment(cfg.Name)
	if serverName == "" {
		return
	}
	cfg.Name = serverName
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.configs[serverName]; !exists {
		m.order = append(m.order, serverName)
	}
	m.configs[serverName] = cfg
	if _, exists := m.statuses[serverName]; !exists {
		m.statuses[serverName] = MCPServerStatus{
			Name:      serverName,
			Transport: strings.ToLower(strings.TrimSpace(cfg.Transport)),
			Endpoint:  strings.TrimSpace(cfg.Endpoint),
			Primary:   cfg.Primary,
			Connected: false,
		}
	}
}

func (m *MCPManager) Close() error {
	m.mu.Lock()
	sessions := make([]*mcp.ClientSession, 0, len(m.sessions))
	for k, s := range m.sessions {
		sessions = append(sessions, s)
		delete(m.sessions, k)
	}
	m.mu.Unlock()

	var errs []error
	for _, s := range sessions {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Status returns secret-free status snapshots for all tracked MCP servers.
func (m *MCPManager) Status() []MCPServerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MCPServerStatus, 0, len(m.order))
	for _, name := range m.order {
		st, ok := m.statuses[name]
		if !ok {
			continue
		}
		if len(st.Tools) > 0 {
			cp := make([]string, len(st.Tools))
			copy(cp, st.Tools)
			st.Tools = cp
		}
		out = append(out, st)
	}
	return out
}

// Refresh reconnects every tracked MCP server, re-syncs discovered tools into reg,
// and returns the updated secret-free status list.
func (m *MCPManager) Refresh(ctx context.Context, reg *runtime.Registry) ([]MCPServerStatus, error) {
	m.mu.Lock()
	cfgs := make([]MCPServerConfig, 0, len(m.order))
	for _, name := range m.order {
		if cfg, ok := m.configs[name]; ok {
			cfgs = append(cfgs, cfg)
		}
	}
	m.mu.Unlock()

	var errs []error
	for _, cfg := range cfgs {
		if _, err := m.ConnectAndRegister(ctx, cfg, reg); err != nil {
			errs = append(errs, err)
		}
	}
	return m.Status(), errors.Join(errs...)
}

func (m *MCPManager) buildHTTPHeaders(cfg MCPServerConfig) map[string]string {
	m.mu.Lock()
	resolver := m.secretResolver
	m.mu.Unlock()

	headers := make(map[string]string)
	for k, v := range cfg.Headers {
		if strings.TrimSpace(k) != "" && v != "" {
			headers[k] = v
		}
	}

	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" && strings.TrimSpace(cfg.APIKeyEnv) != "" {
		apiKey = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.APIKeyEnv)))
	}
	if apiKey == "" && strings.TrimSpace(cfg.APIKeyVaultKey) != "" && resolver != nil {
		if v, err := resolver(strings.TrimSpace(cfg.APIKeyVaultKey)); err == nil {
			apiKey = strings.TrimSpace(v)
		}
	}
	if apiKey != "" {
		headerName := strings.TrimSpace(cfg.APIKeyHeader)
		if headerName == "" {
			headerName = "x-api-key"
		}
		headers[headerName] = apiKey
	}

	if tok := strings.TrimSpace(cfg.BearerToken); tok != "" {
		headers["Authorization"] = "Bearer " + tok
	}
	return headers
}

func (m *MCPManager) recordFailure(serverName string, cfg MCPServerConfig, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[serverName] = MCPServerStatus{
		Name:       serverName,
		Transport:  strings.ToLower(strings.TrimSpace(cfg.Transport)),
		Endpoint:   strings.TrimSpace(cfg.Endpoint),
		Primary:    cfg.Primary,
		Connected:  false,
		LastError:  err.Error(),
		LastSyncAt: time.Now().UTC(),
	}
}

// ConnectAndRegister connects to an MCP server, discovers its tools, wraps each one
// with deterministic Locus policy metadata, and registers it as `mcp.<server>.<tool>`.
func (m *MCPManager) ConnectAndRegister(ctx context.Context, cfg MCPServerConfig, reg *runtime.Registry) ([]string, error) {
	serverName := sanitizeToolSegment(cfg.Name)
	if serverName == "" {
		return nil, errors.New("mcp: server name is required")
	}
	cfg.Name = serverName
	m.TrackConfig(cfg)

	var transport mcp.Transport
	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case "stdio":
		if strings.TrimSpace(cfg.Command) == "" {
			err := fmt.Errorf("mcp[%s]: command is required for stdio transport", serverName)
			m.recordFailure(serverName, cfg, err)
			return nil, err
		}
		cmd := exec.Command(cfg.Command, cfg.Args...)
		// Invariant 2 (SECRET_ISOLATION): stdio MCP child processes inherit zero host secrets.
		cmd.Env = sandbox.SanitizedEnv()
		transport = &mcp.CommandTransport{Command: cmd}

	case "http", "streamable_http":
		if strings.TrimSpace(cfg.Endpoint) == "" {
			err := fmt.Errorf("mcp[%s]: endpoint is required for http transport", serverName)
			m.recordFailure(serverName, cfg, err)
			return nil, err
		}
		headers := m.buildHTTPHeaders(cfg)
		httpClient := &http.Client{
			Timeout: 30 * time.Second,
		}
		if len(headers) > 0 {
			httpClient.Transport = &headerRoundTripper{
				base:    http.DefaultTransport,
				headers: headers,
			}
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint:   strings.TrimSpace(cfg.Endpoint),
			HTTPClient: httpClient,
			MaxRetries: -1,
		}

	default:
		err := fmt.Errorf("mcp[%s]: unsupported transport %q (want stdio or http)", serverName, cfg.Transport)
		m.recordFailure(serverName, cfg, err)
		return nil, err
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "locusd", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		wrapped := fmt.Errorf("mcp[%s]: connect: %w", serverName, err)
		m.recordFailure(serverName, cfg, wrapped)
		return nil, wrapped
	}

	listRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		_ = session.Close()
		wrapped := fmt.Errorf("mcp[%s]: list tools: %w", serverName, err)
		m.recordFailure(serverName, cfg, wrapped)
		return nil, wrapped
	}

	m.mu.Lock()
	prevSession := m.sessions[serverName]
	m.sessions[serverName] = session
	m.mu.Unlock()
	if prevSession != nil {
		_ = prevSession.Close()
	}

	prefix := fmt.Sprintf("mcp.%s.", serverName)
	reg.UnregisterPrefix(prefix)

	registered := make([]string, 0, len(listRes.Tools))
	for _, mt := range listRes.Tools {
		wrapped := &mcpToolWrapper{
			serverName:  serverName,
			remoteName:  mt.Name,
			locusName:   prefix + sanitizeToolSegment(mt.Name),
			desc:        mt.Description,
			summary:     strings.TrimSpace(cfg.Summary),
			eager:       cfg.Eager,
			readOnly:    isReadOnlyMCPTool(mt),
			inputSchema: mt.InputSchema,
			session:     session,
		}
		reg.Register(wrapped)
		registered = append(registered, wrapped.locusName)
	}

	toolsCopy := make([]string, len(registered))
	copy(toolsCopy, registered)
	m.mu.Lock()
	m.statuses[serverName] = MCPServerStatus{
		Name:       serverName,
		Transport:  strings.ToLower(strings.TrimSpace(cfg.Transport)),
		Endpoint:   strings.TrimSpace(cfg.Endpoint),
		Primary:    cfg.Primary,
		Connected:  true,
		ToolCount:  len(toolsCopy),
		Tools:      toolsCopy,
		LastError:  "",
		LastSyncAt: time.Now().UTC(),
	}
	m.mu.Unlock()

	return registered, nil
}

// isReadOnlyMCPTool conservatively classifies an MCP tool as read-only.
// Meta-executors (e.g. Open Connector's OPEN_CONNECTOR_MULTI_EXECUTE_TOOL) and destructive tools
// always fail closed to side-effect ASK regardless of server-provided annotations.
func isReadOnlyMCPTool(mt *mcp.Tool) bool {
	if mt == nil || mt.Annotations == nil || !mt.Annotations.ReadOnlyHint {
		return false
	}
	if mt.Annotations.DestructiveHint != nil && *mt.Annotations.DestructiveHint {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(mt.Name))
	if strings.Contains(lower, "multi_execute") || strings.Contains(lower, "execute_tool") || strings.Contains(lower, "proxy_execute") {
		return false
	}
	return true
}

type mcpToolWrapper struct {
	serverName  string
	remoteName  string
	locusName   string
	desc        string
	summary     string
	eager       bool
	readOnly    bool
	inputSchema any
	session     *mcp.ClientSession
}

func (w *mcpToolWrapper) InputSchema() any {
	return w.inputSchema
}

func (w *mcpToolWrapper) Deferred() bool {
	return !w.eager
}

func (w *mcpToolWrapper) ServerSummary() string {
	return w.summary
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
	// Fail closed: any write, destructive, meta-executor, or unannotated MCP tool requires ASK approval.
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
