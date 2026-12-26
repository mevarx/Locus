package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

// GmailModifyScope is the strictly scoped OAuth scope used by Locus (Trash only, never permanent delete).
const GmailModifyScope = "https://www.googleapis.com/auth/gmail.modify"

type GmailConfig struct {
	BaseURL       string
	HTTPClient    *http.Client
	TokenProvider TokenProvider
}

func (c *GmailConfig) apiBase() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return "https://gmail.googleapis.com/gmail/v1"
	}
	return base
}

func (c *GmailConfig) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *GmailConfig) requireToken(ctx context.Context) (string, error) {
	if c.TokenProvider == nil {
		return "", errors.New("gmail: token provider not configured (run `locus auth gmail`)")
	}
	tok, err := c.TokenProvider(ctx)
	if err != nil || strings.TrimSpace(tok) == "" {
		return "", errors.New("gmail: access token not configured in vault (run `locus auth gmail`)")
	}
	return tok, nil
}

func RegisterGmailTools(reg *runtime.Registry, cfg GmailConfig) {
	reg.Register(&gmailReadTool{cfg: cfg})
	reg.Register(&gmailSendTool{cfg: cfg})
	reg.Register(&gmailTrashTool{cfg: cfg})
}

// --- gmail.read ---

type gmailReadTool struct {
	cfg GmailConfig
}

func (t *gmailReadTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "gmail.read",
		SideEffect:      false,
		UntrustedSource: true, // Always taints the task (Invariant 4).
		ReadOnly:        true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *gmailReadTool) Description() string {
	return "List or fetch Gmail messages under gmail.modify scope (marks task tainted)."
}

func (t *gmailReadTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	token, err := t.cfg.requireToken(ctx)
	if err != nil {
		return runtime.ToolOutput{}, err
	}

	if msgID, _ := args["message_id"].(string); strings.TrimSpace(msgID) != "" {
		endpoint := fmt.Sprintf("%s/users/me/messages/%s?format=full", t.cfg.apiBase(), url.PathEscape(strings.TrimSpace(msgID)))
		body, err := doGmailRequest(ctx, t.cfg.httpClient(), http.MethodGet, endpoint, token, nil)
		if err != nil {
			return runtime.ToolOutput{}, err
		}
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		return runtime.ToolOutput{Data: map[string]any{"message": parsed}, Untrusted: true}, nil
	}

	q, _ := args["query"].(string)
	maxRes := 10
	if v, ok := args["max_results"].(float64); ok && v >= 1 && v <= 50 {
		maxRes = int(v)
	}
	vals := url.Values{}
	vals.Set("maxResults", fmt.Sprintf("%d", maxRes))
	if strings.TrimSpace(q) != "" {
		vals.Set("q", strings.TrimSpace(q))
	}
	endpoint := fmt.Sprintf("%s/users/me/messages?%s", t.cfg.apiBase(), vals.Encode())
	body, err := doGmailRequest(ctx, t.cfg.httpClient(), http.MethodGet, endpoint, token, nil)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	var parsed map[string]any
	_ = json.Unmarshal(body, &parsed)
	return runtime.ToolOutput{Data: map[string]any{"messages": parsed}, Untrusted: true}, nil
}

// --- gmail.send ---

type gmailSendTool struct {
	cfg GmailConfig
}

func (t *gmailSendTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "gmail.send",
		SideEffect:    true,
		DefaultAction: policy.DecisionAsk,
	}
}

func (t *gmailSendTool) Description() string {
	return "Send an email via Gmail API (requires approval)."
}

func (t *gmailSendTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	to, _ := args["to"].(string)
	subject, _ := args["subject"].(string)
	bodyText, _ := args["body"].(string)
	if strings.TrimSpace(to) == "" || strings.TrimSpace(subject) == "" {
		return runtime.ToolOutput{}, errors.New("gmail.send: 'to' and 'subject' are required")
	}
	token, err := t.cfg.requireToken(ctx)
	if err != nil {
		return runtime.ToolOutput{}, err
	}

	rfc := fmt.Sprintf("To: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s", to, subject, bodyText)
	raw := base64.RawURLEncoding.EncodeToString([]byte(rfc))
	payload, _ := json.Marshal(map[string]any{"raw": raw})

	endpoint := fmt.Sprintf("%s/users/me/messages/send", t.cfg.apiBase())
	respBody, err := doGmailRequest(ctx, t.cfg.httpClient(), http.MethodPost, endpoint, token, payload)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	var parsed map[string]any
	_ = json.Unmarshal(respBody, &parsed)
	return runtime.ToolOutput{Data: map[string]any{"sent": parsed}}, nil
}

// --- gmail.trash (batched under gmail.modify; never permanently deletes) ---

type gmailTrashTool struct {
	cfg GmailConfig
}

func (t *gmailTrashTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "gmail.trash",
		SideEffect:    true,
		DefaultAction: policy.DecisionAsk,
	}
}

func (t *gmailTrashTool) Description() string {
	return "Batch-move one or more Gmail messages to Trash under gmail.modify scope (requires single ASK approval; never permanently deletes)."
}

func (t *gmailTrashTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	ids := extractStringSlice(args["message_ids"])
	if len(ids) == 0 {
		if single, _ := args["message_id"].(string); strings.TrimSpace(single) != "" {
			ids = []string{strings.TrimSpace(single)}
		}
	}
	if len(ids) == 0 {
		return runtime.ToolOutput{}, errors.New("gmail.trash: missing required 'message_ids' array or 'message_id'")
	}
	token, err := t.cfg.requireToken(ctx)
	if err != nil {
		return runtime.ToolOutput{}, err
	}

	trashed := make([]string, 0, len(ids))
	for _, id := range ids {
		endpoint := fmt.Sprintf("%s/users/me/messages/%s/trash", t.cfg.apiBase(), url.PathEscape(id))
		if _, err := doGmailRequest(ctx, t.cfg.httpClient(), http.MethodPost, endpoint, token, []byte("{}")); err != nil {
			return runtime.ToolOutput{Data: map[string]any{"trashed": trashed, "failed_id": id}}, err
		}
		trashed = append(trashed, id)
	}
	return runtime.ToolOutput{Data: map[string]any{"trashed": trashed, "count": len(trashed)}}, nil
}

func extractStringSlice(v any) []string {
	switch arr := v.(type) {
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func doGmailRequest(ctx context.Context, client *http.Client, method, endpoint, token string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gmail http %s: %w", method, err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		msg := strings.ReplaceAll(strings.TrimSpace(string(respBytes)), token, "[REDACTED]")
		return nil, fmt.Errorf("gmail api error (%d): %s", resp.StatusCode, msg)
	}
	return respBytes, nil
}
