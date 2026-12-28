package tools

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

const (
	webReadMaxBytes       = 2 * 1024 * 1024
	webReadDefaultMaxChar = 8000
	webReadHardMaxChar    = 16000
)

var (
	reNoiseBlock = regexp.MustCompile(`(?is)<(script|style|noscript|svg|template)\b[^>]*>.*?</(script|style|noscript|svg|template)>`)
	reHTMLTitle  = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	reHTMLBlock  = regexp.MustCompile(`(?i)</?(p|div|li|tr|br|h[1-6]|section|article|header|footer|main|blockquote|pre)\b[^>]*>`)
	reHTMLTag    = regexp.MustCompile(`(?s)<[^>]+>`)
	reMultiSpace = regexp.MustCompile(`[ \t\f\v]+`)
	reMultiNL    = regexp.MustCompile(`\n{3,}`)
)

// WebReadTool is a zero-RAM read-only public web fetcher (Arana-inspired) using
// DNS-pinned SSRF protection, noise/hidden stripping, and <untrusted_web_content> wrapping.
type WebReadTool struct{}

func NewWebReadTool() *WebReadTool {
	return &WebReadTool{}
}

func (t *WebReadTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "web.read",
		ReadOnly:        true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *WebReadTool) Description() string {
	return "Read a public http(s) web page without starting a browser (0 MiB RAM, SSRF-protected, sanitized, marks task tainted)."
}

func (t *WebReadTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":       map[string]any{"type": "string", "description": "Public http(s) URL to read"},
			"max_chars": map[string]any{"type": "integer", "description": "Maximum text characters (default 8000, max 16000)"},
		},
		"required": []string{"url"},
	}
}

func extractReadableHTML(raw, sourceURL string, maxChars int) (title, wrappedText string, truncated bool) {
	if maxChars <= 0 {
		maxChars = webReadDefaultMaxChar
	}
	if maxChars > webReadHardMaxChar {
		maxChars = webReadHardMaxChar
	}

	if m := reHTMLTitle.FindStringSubmatch(raw); len(m) == 2 {
		title = strings.TrimSpace(html.UnescapeString(reHTMLTag.ReplaceAllString(m[1], "")))
		title = policy.SanitizeUntrustedText(title, 200)
	}

	cleaned := reNoiseBlock.ReplaceAllString(raw, " ")
	cleaned = reHTMLBlock.ReplaceAllString(cleaned, "\n")
	cleaned = reHTMLTag.ReplaceAllString(cleaned, " ")
	cleaned = html.UnescapeString(cleaned)
	cleaned = reMultiSpace.ReplaceAllString(cleaned, " ")
	cleaned = strings.ReplaceAll(cleaned, " \n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\n ", "\n")
	cleaned = reMultiNL.ReplaceAllString(cleaned, "\n\n")
	cleaned = strings.TrimSpace(cleaned)

	sanitized := policy.SanitizeUntrustedText(cleaned, maxChars)
	truncated = strings.HasSuffix(sanitized, "\n[truncated]")
	wrappedText = policy.WrapUntrustedContent(sourceURL, sanitized)
	return title, wrappedText, truncated
}

func (t *WebReadTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	rawURL, _ := args["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if err := policy.ValidatePublicHTTPURL(rawURL); err != nil {
		return runtime.ToolOutput{Untrusted: true}, fmt.Errorf("web.read blocked URL: %w", err)
	}
	maxChars := webReadDefaultMaxChar
	switch v := args["max_chars"].(type) {
	case float64:
		if v > 0 {
			maxChars = int(v)
		}
	case int:
		if v > 0 {
			maxChars = v
		}
	}

	client := policy.NewSafeHTTPClient(15 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	req.Header.Set("User-Agent", "Locus/1.0 (+web.read)")
	req.Header.Set("Accept", "text/html,text/plain,application/xhtml+xml;q=0.9,*/*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, fmt.Errorf("web.read fetch failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return runtime.ToolOutput{Untrusted: true}, fmt.Errorf("web.read HTTP %d", resp.StatusCode)
	}
	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, webReadMaxBytes+1))
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, fmt.Errorf("web.read body error: %w", err)
	}
	if len(bodyBytes) == 0 {
		return runtime.ToolOutput{Untrusted: true}, errors.New("web.read received empty response")
	}
	title, wrapped, truncated := extractReadableHTML(string(bodyBytes), finalURL, maxChars)
	return runtime.ToolOutput{
		Untrusted: true,
		Data: map[string]any{
			"url":       finalURL,
			"title":     title,
			"text":      wrapped,
			"truncated": truncated,
		},
	}, nil
}
