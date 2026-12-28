package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

var validOpenAIToolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func TestOpenAICompatToolNameRoundTrip(t *testing.T) {
	var seenNames []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		for _, tool := range body.Tools {
			seenNames = append(seenNames, tool.Function.Name)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{
				"message": {
					"role": "assistant",
					"tool_calls": [{
						"id": "call_1",
						"type": "function",
						"function": {"name": "fs_read", "arguments": "{\"path\":\"README.md\"}"}
					}]
				}
			}],
			"usage": {"total_tokens": 42}
		}`))
	}))
	defer srv.Close()

	client := &OpenAICompatClient{
		baseURL:       srv.URL,
		apiKey:        "test-key",
		model:         "deepseek-v4-pro",
		httpClient:    srv.Client(),
		contextWindow: DefaultContextWindowTokens,
	}

	resp, err := client.Complete(context.Background(), LLMRequest{
		Tools: []ToolDescriptor{
			{Name: "fs.read", Description: "Read a file"},
			{Name: "fs_read", Description: "Colliding tool name"},
			{Name: "mcp.openconnector.send_email_with_very_long_provider_prefix_name_exceeding_limit", Description: "Long name"},
		},
	})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if len(seenNames) != 3 {
		t.Fatalf("expected 3 tools sent, got %d (%v)", len(seenNames), seenNames)
	}
	seenSet := map[string]bool{}
	for _, n := range seenNames {
		if !validOpenAIToolName.MatchString(n) {
			t.Errorf("invalid OpenAI wire tool name: %q", n)
		}
		if seenSet[n] {
			t.Errorf("duplicate OpenAI wire tool name: %q", n)
		}
		seenSet[n] = true
	}
	if resp.ToolCall == nil || resp.ToolCall.Name != "fs.read" {
		t.Fatalf("expected canonical tool name fs.read, got %+v", resp.ToolCall)
	}
	if resp.ToolCall.Args["path"] != "README.md" {
		t.Fatalf("expected path=README.md, got %+v", resp.ToolCall.Args)
	}
}

func TestOpenAICompatRealCostAndBYOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{"message": {"role": "assistant", "content": "ok"}}],
			"usage": {
				"total_tokens": 500,
				"cost": 0.0125,
				"is_byok": true,
				"cost_details": {"upstream_inference_cost": 0.0025}
			}
		}`))
	}))
	defer srv.Close()

	client := &OpenAICompatClient{
		baseURL:       srv.URL,
		apiKey:        "test-key",
		model:         "test-model",
		httpClient:    srv.Client(),
		contextWindow: DefaultContextWindowTokens,
	}
	resp, err := client.Complete(context.Background(), LLMRequest{})
	if err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	want := 0.015
	if resp.CostUSD < want-1e-9 || resp.CostUSD > want+1e-9 {
		t.Fatalf("expected real+BYOK cost %.6f, got %.6f", want, resp.CostUSD)
	}
}
