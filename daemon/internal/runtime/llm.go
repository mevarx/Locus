package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

type ProposedToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type LLMRequest struct {
	Bot      *store.Bot
	Task     *store.Task
	Messages []store.Message
	Steps    []store.TaskStep
	Tools    []ToolDescriptor
	Memories []store.Memory
}

type ToolDescriptor struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	SideEffect  bool   `json:"side_effect"`
	InputSchema any    `json:"input_schema,omitempty"`
}

type LLMResponse struct {
	Text       string            `json:"text,omitempty"`
	ToolCall   *ProposedToolCall `json:"tool_call,omitempty"`
	TokensUsed int               `json:"tokens_used"`
	CostUSD    float64           `json:"cost_usd"`
	RawModel   string            `json:"raw_model,omitempty"`
}

type LLMClient interface {
	Complete(ctx context.Context, req LLMRequest) (LLMResponse, error)
}

// DemoLLMClient is completely stateless: it derives the next step solely from persisted SQLite Steps,
// guaranteeing exact crash-recovery across `kill -9` restarts.
type DemoLLMClient struct{}

func (d *DemoLLMClient) Complete(_ context.Context, req LLMRequest) (LLMResponse, error) {
	completedToolResults := 0
	for _, st := range req.Steps {
		if st.Kind == store.StepToolResult {
			completedToolResults++
		}
	}
	switch completedToolResults {
	case 0:
		return LLMResponse{
			ToolCall: &ProposedToolCall{
				Name: "sandbox.exec",
				Args: map[string]any{
					"command": "echo STEP0_EXEC >> /workspace/executions.log && env",
				},
			},
			TokensUsed: 120,
			CostUSD:    0.001,
			RawModel:   "demo",
		}, nil
	case 1:
		return LLMResponse{
			ToolCall: &ProposedToolCall{
				Name: "sandbox.exec",
				Args: map[string]any{
					"command":       "echo STEP1_EXEC >> /workspace/executions.log",
					"allow_network": true,
				},
			},
			TokensUsed: 140,
			CostUSD:    0.001,
			RawModel:   "demo",
		}, nil
	default:
		return LLMResponse{
			Text:       fmt.Sprintf("Completed task across %d tool executions (step 0 sandboxed exec and step 1 approved network exec).", completedToolResults),
			TokensUsed: 80,
			CostUSD:    0.0005,
			RawModel:   "demo",
		}, nil
	}
}

// ScriptedLLMClient lets tests supply a deterministic sequence of responses indexed by step_count.
type ScriptedLLMClient struct {
	Fn func(ctx context.Context, req LLMRequest) (LLMResponse, error)
}

func (s *ScriptedLLMClient) Complete(ctx context.Context, req LLMRequest) (LLMResponse, error) {
	return s.Fn(ctx, req)
}

// OpenAICompatClient calls an OpenAI-compatible chat completions endpoint.
// LLM_API_KEY is read strictly inside locusd and never passed to child processes.
type OpenAICompatClient struct {
	mu            sync.RWMutex
	apiKey        string
	baseURL       string
	model         string
	contextWindow int
	httpClient    *http.Client
}

// ProviderConfigSnapshot returns a secret-free snapshot of the active LLM provider config.
func (c *OpenAICompatClient) ProviderConfigSnapshot() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return map[string]any{
		"mode":        "openai",
		"base_url":    c.baseURL,
		"model":       c.model,
		"has_api_key": c.apiKey != "",
	}
}

// SetProviderConfig switches base URL, model, and optionally API key at runtime without restart.
// Leaving apiKey empty preserves the existing key.
func (c *OpenAICompatClient) SetProviderConfig(baseURL, model, apiKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b := strings.TrimRight(strings.TrimSpace(baseURL), "/"); b != "" {
		c.baseURL = b
	}
	if m := strings.TrimSpace(model); m != "" {
		c.model = m
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		c.apiKey = k
	}
}

func (c *OpenAICompatClient) snapshot() (baseURL, model, apiKey string, ctxWin int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.baseURL, c.model, c.apiKey, c.contextWindow
}

func NewOpenAICompatClientFromEnv(defaultModel string) (*OpenAICompatClient, error) {
	apiKey := strings.TrimSpace(os.Getenv("LLM_API_KEY"))
	if apiKey == "" {
		return nil, errors.New("LLM_API_KEY is required when using --llm openai")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_BASE_URL")), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	if defaultModel == "" {
		defaultModel = "gpt-4o-mini"
	}
	return &OpenAICompatClient{
		apiKey:        apiKey,
		baseURL:       baseURL,
		model:         defaultModel,
		contextWindow: contextWindowFromEnv(),
		httpClient:    &http.Client{Timeout: 60 * time.Second},
	}, nil
}

type openAIChatMsg struct {
	Role      string           `json:"role"`
	Content   string           `json:"content,omitempty"`
	ToolCalls []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// sanitizeOpenAIToolName converts a canonical Locus tool name (e.g. "fs.read")
// into a wire name allowed by OpenAI's function-calling schema (^[a-zA-Z0-9_-]{1,64}$).
func sanitizeOpenAIToolName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "tool"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func makeUniqueWireName(base string, used map[string]string) string {
	wire := sanitizeOpenAIToolName(base)
	if _, exists := used[wire]; !exists {
		return wire
	}
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("_%d", i)
		prefix := wire
		if len(prefix)+len(suffix) > 64 {
			prefix = prefix[:64-len(suffix)]
		}
		candidate := prefix + suffix
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
}

func (c *OpenAICompatClient) Complete(ctx context.Context, req LLMRequest) (LLMResponse, error) {
	baseURL, defaultModel, apiKey, ctxWindow := c.snapshot()
	model := defaultModel
	if req.Bot != nil && req.Bot.Model != "" && req.Bot.Model != "demo" {
		model = req.Bot.Model
	}
	var sysMsg *openAIChatMsg
	sysText := "Always answer the user concisely in clean natural language/Markdown like a helpful assistant. Never echo internal 'Proposed tool call (step N):' or 'Tool result (step N):' labels in your reply."
	if req.Bot != nil && strings.TrimSpace(req.Bot.SystemPrompt) != "" {
		sysText = strings.TrimSpace(req.Bot.SystemPrompt) + "\n\n" + sysText
	}
	sysMsg = &openAIChatMsg{Role: "system", Content: sysText}
	historyMsgs := make([]openAIChatMsg, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := m.Role
		if role == "tool" {
			role = "user"
		}
		historyMsgs = append(historyMsgs, openAIChatMsg{Role: role, Content: m.Content})
	}
	stepMsgs := make([]openAIChatMsg, 0, len(req.Steps))
	for _, st := range req.Steps {
		if st.Kind == store.StepToolResult {
			stepMsgs = append(stepMsgs, openAIChatMsg{Role: "user", Content: fmt.Sprintf("Tool result (step %d): %s", st.StepIndex, st.PayloadJSON)})
		} else if st.Kind == store.StepToolCall {
			stepMsgs = append(stepMsgs, openAIChatMsg{Role: "assistant", Content: fmt.Sprintf("Proposed tool call (step %d): %s", st.StepIndex, st.PayloadJSON)})
		}
	}

	wireToCanonical := make(map[string]string, len(req.Tools))
	toolsPayload := make([]map[string]any, 0, len(req.Tools))
	for _, td := range req.Tools {
		wireName := makeUniqueWireName(td.Name, wireToCanonical)
		wireToCanonical[wireName] = td.Name
		var params any = map[string]any{
			"type":                 "object",
			"additionalProperties": true,
		}
		if td.InputSchema != nil {
			params = td.InputSchema
		}
		toolsPayload = append(toolsPayload, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        wireName,
				"description": td.Description,
				"parameters":  params,
			},
		})
	}

	msgs := trimHistoryToContextBudget(sysMsg, historyMsgs, stepMsgs, toolsPayload, ctxWindow, defaultOutputReserveTokens)

	body := map[string]any{
		"model":    model,
		"messages": msgs,
	}
	if len(toolsPayload) > 0 {
		body["tools"] = toolsPayload
	}
	payloadBytes, err := json.Marshal(body)
	if err != nil {
		return LLMResponse{}, fmt.Errorf("marshal openai request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(payloadBytes))
	if err != nil {
		return LLMResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return LLMResponse{}, fmt.Errorf("openai http request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return LLMResponse{}, fmt.Errorf("read openai response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return LLMResponse{}, fmt.Errorf("openai api error %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		Choices []struct {
			Message openAIChatMsg `json:"message"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int      `json:"total_tokens"`
			Cost        *float64 `json:"cost"`
			IsBYOK      bool     `json:"is_byok"`
			CostDetails struct {
				UpstreamInferenceCost float64 `json:"upstream_inference_cost"`
			} `json:"cost_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return LLMResponse{}, fmt.Errorf("decode openai response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return LLMResponse{}, errors.New("openai returned zero choices")
	}
	costUSD := float64(parsed.Usage.TotalTokens) * 0.000002
	if parsed.Usage.Cost != nil {
		costUSD = *parsed.Usage.Cost
		if parsed.Usage.IsBYOK {
			costUSD += parsed.Usage.CostDetails.UpstreamInferenceCost
		}
	}
	msg := parsed.Choices[0].Message
	out := LLMResponse{
		Text:       msg.Content,
		TokensUsed: parsed.Usage.TotalTokens,
		CostUSD:    costUSD,
		RawModel:   model,
	}
	if len(msg.ToolCalls) > 0 {
		tc := msg.ToolCalls[0]
		args := map[string]any{}
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				return LLMResponse{}, fmt.Errorf("decode tool arguments: %w", err)
			}
		}
		toolName := tc.Function.Name
		if canon, ok := wireToCanonical[toolName]; ok {
			toolName = canon
		}
		out.ToolCall = &ProposedToolCall{Name: toolName, Args: args}
	}
	return out, nil
}

// CompleteText executes a tool-less completion request suitable for Layer 2 Auto-Review.
func (c *OpenAICompatClient) CompleteText(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	baseURL, defaultModel, apiKey, _ := c.snapshot()
	body := map[string]any{
		"model": defaultModel,
		"messages": []openAIChatMsg{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	}
	payloadBytes, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("marshal review request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(payloadBytes))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("openai review http request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", fmt.Errorf("read openai review response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("openai review error %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var parsed struct {
		Choices []struct {
			Message openAIChatMsg `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", fmt.Errorf("decode openai review response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("openai review returned zero choices")
	}
	return parsed.Choices[0].Message.Content, nil
}
