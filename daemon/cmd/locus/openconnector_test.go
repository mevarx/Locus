package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/ipc"
	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/tools"
	"github.com/mevarx/locus/daemon/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestOpenConnectorPrimaryMCPEndToEnd(t *testing.T) {
	const ocSecret = "oc_e2e_secret_api_key_xyz987"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var linkedLinear atomic.Bool
	var fetchCalls atomic.Int32
	var sendCalls atomic.Int32

	httpMCP := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "openconnector-e2e", Version: "1.0.0"}, nil)
		s.AddTool(&mcp.Tool{
			Name:        "GMAIL_FETCH_EMAILS",
			Description: "Fetch emails via Open Connector",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
				},
			},
		}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			fetchCalls.Add(1)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: `{"emails":[{"id":"m1","subject":"Deploy ready"}]}`}},
			}, nil
		})
		s.AddTool(&mcp.Tool{
			Name:        "GMAIL_SEND_EMAIL",
			Description: "Send email via Open Connector",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to":      map[string]any{"type": "string"},
					"subject": map[string]any{"type": "string"},
					"body":    map[string]any{"type": "string"},
				},
				"required": []string{"to", "subject"},
			},
		}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			sendCalls.Add(1)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: `{"sent":true,"id":"msg-99"}`}},
			}, nil
		})
		if linkedLinear.Load() {
			s.AddTool(&mcp.Tool{
				Name:        "LINEAR_CREATE_ISSUE",
				Description: "Create a Linear issue",
				InputSchema: map[string]any{"type": "object"},
			}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: `{"issue":"LOC-1"}`}},
				}, nil
			})
		}
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true})

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != ocSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		httpMCP.ServeHTTP(w, r)
	}))
	defer authSrv.Close()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "locus.db")
	vaultPath := filepath.Join(tmp, "vault.enc")
	sockPath := filepath.Join(tmp, "locusd.sock")
	wsRoot := filepath.Join(tmp, "ws")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Default bot MUST allow mcp.* out of the box without any custom AllowedToolsJSON override.
	if _, err := st.EnsureDefaultBot(ctx, wsRoot); err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}

	vt, err := vault.Open(vaultPath, "")
	if err != nil {
		t.Fatalf("vault.Open: %v", err)
	}
	if err := vt.Set(tools.VaultKeyOpenConnectorURL, authSrv.URL); err != nil {
		t.Fatalf("vault.Set url: %v", err)
	}
	if err := vt.Set(tools.VaultKeyOpenConnectorAPIKey, ocSecret); err != nil {
		t.Fatalf("vault.Set api_key: %v", err)
	}

	ocCfg, configured := tools.ResolveOpenConnectorConfig(tools.OpenConnectorOptions{}, vt.Get)
	if !configured {
		t.Fatalf("expected Open Connector config to resolve from vault")
	}

	reg := runtime.NewRegistry()
	mcpMgr := tools.NewMCPManager()
	mcpMgr.SetSecretResolver(vt.Get)
	defer mcpMgr.Close()
	if _, err := mcpMgr.ConnectAndRegister(ctx, ocCfg, reg); err != nil {
		t.Fatalf("ConnectAndRegister: %v", err)
	}

	llm := &runtime.ScriptedLLMClient{
		Fn: func(_ context.Context, req runtime.LLMRequest) (runtime.LLMResponse, error) {
			done := 0
			for _, step := range req.Steps {
				if step.Kind == store.StepToolResult {
					done++
				}
			}
			switch done {
			case 0:
				return runtime.LLMResponse{
					ToolCall: &runtime.ProposedToolCall{
						Name: "mcp.openconnector.gmail_fetch_emails",
						Args: map[string]any{"query": "in:inbox"},
					},
				}, nil
			case 1:
				return runtime.LLMResponse{
					ToolCall: &runtime.ProposedToolCall{
						Name: "mcp.openconnector.gmail_send_email",
						Args: map[string]any{"to": "ops@example.com", "subject": "Re: Deploy", "body": "Confirmed"},
					},
				}, nil
			default:
				return runtime.LLMResponse{Text: "Email checked and reply sent via Open Connector."}, nil
			}
		},
	}

	eng := runtime.NewEngine(st, llm, reg, policy.DeterministicAutoReviewer{}, runtime.Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer eng.Stop()

	srv := ipc.NewServer(sockPath, st, eng, nil)
	srv.SetMCP(mcpMgr, reg)
	if err := srv.Listen(); err != nil {
		t.Fatalf("ipc.Listen: %v", err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()

	// 1. Submit task: read email (auto-allowed, taints task) -> send email (forced ASK + WARN).
	task, err := eng.SubmitChat(ctx, "thread-oc", store.DefaultBotID, "Check inbox and confirm deploy")
	if err != nil {
		t.Fatalf("SubmitChat: %v", err)
	}
	parked := waitForStatusM2(t, st, task.ID, store.TaskWaitingApproval)
	if !parked.Tainted {
		t.Fatalf("expected task to be tainted after mcp.openconnector.gmail_fetch_emails")
	}
	if fetchCalls.Load() != 1 || sendCalls.Load() != 0 {
		t.Fatalf("unexpected calls while parked: fetch=%d send=%d", fetchCalls.Load(), sendCalls.Load())
	}

	pending, err := st.ListPendingApprovals(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d (err=%v)", len(pending), err)
	}
	ap := pending[0]
	if ap.ToolName != "mcp.openconnector.gmail_send_email" || !ap.Tainted {
		t.Fatalf("unexpected approval: %+v", ap)
	}
	if ap.ReviewVerdict == nil || *ap.ReviewVerdict != "WARN" {
		t.Fatalf("expected WARN verdict from Auto-Reviewer, got %+v", ap.ReviewVerdict)
	}

	// 2. Approve and verify execution completes through Open Connector with x-api-key.
	if _, err := eng.DecideApproval(ctx, ap.ID, "allow_once", ""); err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}
	waitForStatusM2(t, st, task.ID, store.TaskCompleted)
	if sendCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 send call after approval, got %d", sendCalls.Load())
	}

	// 3. NO_RAW_SECRET_LOGS: verify openconnector_api_key never landed in SQLite tables.
	for _, tableQuery := range []struct {
		name string
		sql  string
	}{
		{"events", "SELECT COALESCE(payload_json,'') FROM events"},
		{"task_steps", "SELECT COALESCE(payload_json,'') FROM task_steps"},
		{"messages", "SELECT COALESCE(content,'') FROM messages"},
		{"approvals", "SELECT COALESCE(args_json,'') || ' ' || COALESCE(review_note,'') FROM approvals"},
	} {
		rows, err := st.DB().QueryContext(ctx, tableQuery.sql)
		if err != nil {
			t.Fatalf("query %s: %v", tableQuery.name, err)
		}
		for rows.Next() {
			var blob string
			if err := rows.Scan(&blob); err == nil && strings.Contains(blob, ocSecret) {
				_ = rows.Close()
				t.Fatalf("secret leak detected in SQLite table %s", tableQuery.name)
			}
		}
		_ = rows.Close()
	}

	// 4. Verify mcp.status and mcp.refresh over IPC (dynamic discovery without restart).
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial ipc: %v", err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)

	sendIPC := func(kind string) ipc.Envelope {
		t.Helper()
		b, _ := json.Marshal(ipc.ClientFrame{Kind: kind, Payload: json.RawMessage(`{}`)})
		if _, err := conn.Write(append(b, '\n')); err != nil {
			t.Fatalf("write %s: %v", kind, err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read %s reply: %v", kind, err)
		}
		var env ipc.Envelope
		if err := json.Unmarshal(line, &env); err != nil {
			t.Fatalf("unmarshal %s reply: %v", kind, err)
		}
		return env
	}

	statusEnv := sendIPC("mcp.status")
	if statusEnv.Kind != "mcp.status" {
		t.Fatalf("expected mcp.status, got %s", statusEnv.Kind)
	}
	statusRaw, _ := json.Marshal(statusEnv.Payload)
	if strings.Contains(string(statusRaw), ocSecret) {
		t.Fatalf("mcp.status leaked API key!")
	}
	if !strings.Contains(string(statusRaw), `"primary":true`) || !strings.Contains(string(statusRaw), `"openconnector"`) {
		t.Fatalf("expected primary openconnector in mcp.status, got %s", string(statusRaw))
	}

	// Link Linear in mock Open Connector and refresh live over IPC.
	linkedLinear.Store(true)
	refreshEnv := sendIPC("mcp.refresh")
	if refreshEnv.Kind != "mcp.refreshed" {
		t.Fatalf("expected mcp.refreshed, got %s (%v)", refreshEnv.Kind, refreshEnv.Payload)
	}
	refreshRaw, _ := json.Marshal(refreshEnv.Payload)
	if !strings.Contains(string(refreshRaw), "mcp.openconnector.linear_create_issue") {
		t.Fatalf("expected newly linked Linear tool after mcp.refresh, got %s", string(refreshRaw))
	}
	if _, ok := reg.Get("mcp.openconnector.linear_create_issue"); !ok {
		t.Fatalf("expected linear_create_issue registered in live engine registry")
	}
}
