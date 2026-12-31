package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

type deferredFakeTool struct {
	name     string
	desc     string
	summary  string
	deferred bool
	schema   any
	calls    int
	lastArgs map[string]any
	mu       sync.Mutex
}

func (d *deferredFakeTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          d.name,
		ReadOnly:      true,
		DefaultAction: policy.DecisionAllow,
	}
}
func (d *deferredFakeTool) Description() string   { return d.desc }
func (d *deferredFakeTool) InputSchema() any      { return d.schema }
func (d *deferredFakeTool) Deferred() bool        { return d.deferred }
func (d *deferredFakeTool) ServerSummary() string { return d.summary }
func (d *deferredFakeTool) Execute(_ context.Context, _ *store.Bot, args map[string]any) (ToolOutput, error) {
	d.mu.Lock()
	d.calls++
	d.lastArgs = args
	d.mu.Unlock()
	return ToolOutput{Data: map[string]any{"ok": true, "tool": d.name}}, nil
}

func hasDescriptor(descs []ToolDescriptor, name string) (ToolDescriptor, bool) {
	for _, d := range descs {
		if d.Name == name {
			return d, true
		}
	}
	return ToolDescriptor{}, false
}

func TestToolSearchLazyDiscoveryAndBM25Ranking(t *testing.T) {
	t.Setenv("LOCUS_MCP_LAZY", "1")
	reg := NewRegistry()
	runner, _ := sandbox.NewRunner(context.Background(), nil)
	RegisterBuiltinTools(reg, runner)

	// Without deferred tools, tools.search should not be advertised.
	if _, ok := hasDescriptor(reg.DescriptorsForTask(nil), ToolSearchName); ok {
		t.Fatalf("tools.search should be omitted when no deferred tools exist")
	}

	gmailTool := &deferredFakeTool{
		name:     "mcp.openconnector.gmail_fetch_emails",
		desc:     "Fetch emails from Gmail inbox matching a query",
		summary:  "Email, chat, and issue tracker gateway",
		deferred: true,
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":       map[string]any{"type": "string"},
				"max_results": map[string]any{"type": "integer"},
				"labels":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
	}
	linearTool := &deferredFakeTool{
		name:     "mcp.openconnector.linear_create_issue",
		desc:     "Create a new Linear issue ticket",
		summary:  "Email, chat, and issue tracker gateway",
		deferred: true,
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":   map[string]any{"type": "string"},
				"team_id": map[string]any{"type": "string"},
			},
		},
	}
	eagerTool := &deferredFakeTool{
		name:     "mcp.local.ping",
		desc:     "Check local health",
		deferred: false,
	}
	reg.Register(gmailTool)
	reg.Register(linearTool)
	reg.Register(eagerTool)

	// Registry.Descriptors() still returns all tools for existing callers.
	if _, ok := hasDescriptor(reg.Descriptors(), gmailTool.name); !ok {
		t.Fatalf("expected full Descriptors() to include deferred tool")
	}

	// DescriptorsForTask(nil) hides deferred tools and includes tools.search with server summary.
	initial := reg.DescriptorsForTask(nil)
	if _, ok := hasDescriptor(initial, gmailTool.name); ok {
		t.Fatalf("expected deferred gmail tool hidden initially")
	}
	if _, ok := hasDescriptor(initial, eagerTool.name); !ok {
		t.Fatalf("expected eager tool visible initially")
	}
	searchDesc, ok := hasDescriptor(initial, ToolSearchName)
	if !ok {
		t.Fatalf("expected tools.search descriptor when deferred tools exist")
	}
	if !strings.Contains(searchDesc.Description, "openconnector (2 tools: Email, chat, and issue tracker gateway)") {
		t.Fatalf("unexpected tools.search summary: %q", searchDesc.Description)
	}

	// Execute tools.search for "gmail labels" — should rank gmail tool first.
	searchTool, _ := reg.Get(ToolSearchName)
	out, err := searchTool.Execute(context.Background(), nil, map[string]any{
		"query": "gmail labels",
		"limit": float64(1),
	})
	if err != nil {
		t.Fatalf("tools.search Execute: %v", err)
	}
	revealed, _ := out.Data["revealed"].([]string)
	if len(revealed) != 1 || revealed[0] != gmailTool.name {
		t.Fatalf("expected [%s], got %v", gmailTool.name, revealed)
	}

	// Zero-match query returns empty lists cleanly.
	emptyOut, err := searchTool.Execute(context.Background(), nil, map[string]any{"query": "xyznonexistent"})
	if err != nil {
		t.Fatalf("tools.search zero-match: %v", err)
	}
	if r, _ := emptyOut.Data["revealed"].([]string); len(r) != 0 {
		t.Fatalf("expected empty revealed list, got %v", r)
	}
	if m, _ := emptyOut.Data["matches"].([]map[string]any); len(m) != 0 {
		t.Fatalf("expected empty matches list, got %v", m)
	}

	// Persisted StepToolResult replay restores revealed tools (crash recovery).
	resBytes, _ := json.Marshal(map[string]any{
		"tool": ToolSearchName,
		"data": out.Data,
	})
	replayed := revealedToolsFromSteps([]store.TaskStep{
		{Kind: store.StepToolResult, PayloadJSON: string(resBytes)},
	})
	after := reg.DescriptorsForTask(replayed)
	if _, ok := hasDescriptor(after, gmailTool.name); !ok {
		t.Fatalf("expected revealed gmail tool visible after replay")
	}
	if _, ok := hasDescriptor(after, linearTool.name); ok {
		t.Fatalf("expected unrevealed linear tool to stay hidden")
	}

	// LOCUS_MCP_LAZY=0 keeps deferred tools eager and hides tools.search.
	t.Setenv("LOCUS_MCP_LAZY", "0")
	allEager := reg.DescriptorsForTask(nil)
	if _, ok := hasDescriptor(allEager, gmailTool.name); !ok {
		t.Fatalf("expected gmail tool eager when LOCUS_MCP_LAZY=0")
	}
	if _, ok := hasDescriptor(allEager, ToolSearchName); ok {
		t.Fatalf("expected tools.search hidden when LOCUS_MCP_LAZY=0")
	}
}

func TestEngineLazyMCPSearchRevealAndArgRepair(t *testing.T) {
	t.Setenv("LOCUS_MCP_LAZY", "1")
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	wsRoot := t.TempDir()
	bot, err := st.EnsureDefaultBot(ctx, wsRoot)
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}
	runner, _ := sandbox.NewRunner(ctx, nil)
	reg := NewRegistry()
	RegisterBuiltinTools(reg, runner)

	gmail := &deferredFakeTool{
		name:     "mcp.openconnector.gmail_search",
		desc:     "Search Gmail messages",
		summary:  "Open Connector gateway",
		deferred: true,
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"labels": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
				},
			},
		},
	}
	reg.Register(gmail)

	var turn int
	llm := &ScriptedLLMClient{
		Fn: func(_ context.Context, req LLMRequest) (LLMResponse, error) {
			turn++
			switch turn {
			case 1:
				if _, ok := hasDescriptor(req.Tools, gmail.name); ok {
					t.Errorf("turn 1 should not expose deferred tool %s", gmail.name)
				}
				if _, ok := hasDescriptor(req.Tools, ToolSearchName); !ok {
					t.Errorf("turn 1 should expose %s", ToolSearchName)
				}
				return LLMResponse{
					ToolCall: &ProposedToolCall{
						Name: ToolSearchName,
						Args: map[string]any{"query": "gmail"},
					},
				}, nil
			case 2:
				if _, ok := hasDescriptor(req.Tools, gmail.name); !ok {
					t.Errorf("turn 2 should expose revealed tool %s", gmail.name)
				}
				// Pass stringified JSON array to exercise arg_repair before execution.
				return LLMResponse{
					ToolCall: &ProposedToolCall{
						Name: gmail.name,
						Args: map[string]any{"labels": `["INBOX", "UNREAD"]`},
					},
				}, nil
			default:
				return LLMResponse{Text: "done"}, nil
			}
		},
	}

	eng := NewEngine(st, llm, reg, nil, Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	tk, err := eng.SubmitChat(ctx, "thr-lazy", bot.ID, "search gmail")
	if err != nil {
		t.Fatalf("SubmitChat: %v", err)
	}
	waitForTaskStatus(t, st, tk.ID, store.TaskCompleted)

	gmail.mu.Lock()
	defer gmail.mu.Unlock()
	if gmail.calls != 1 {
		t.Fatalf("expected gmail tool called once, got %d", gmail.calls)
	}
	labels, ok := gmail.lastArgs["labels"].([]any)
	if !ok || len(labels) != 2 || labels[0] != "INBOX" {
		t.Fatalf("expected repaired []any labels, got %#v", gmail.lastArgs["labels"])
	}
}
