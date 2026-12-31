package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/store"
)

const (
	ToolSearchName           = "tools.search"
	defaultToolSearchLimit   = 3
	maxToolSearchLimit       = 10
	toolSearchDescRuneLimit  = 600
	bm25K1                   = 1.5
	bm25B                    = 0.75
)

type toolSearchDoc struct {
	name          string
	description   string
	sideEffect    bool
	inputSchema   any
	serverSummary string
	tokens        []string
	termFreq      map[string]int
}

func tokenizeSearchText(s string) []string {
	var tokens []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			tokens = append(tokens, buf.String())
			buf.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func extractSchemaPropertyNames(schema any) []string {
	m := normalizeSchemaMap(schema)
	if len(m) == 0 {
		return nil
	}
	props, ok := m["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	names := make([]string, 0, len(props))
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

func buildToolSearchDoc(t Tool) toolSearchDoc {
	meta := t.Meta()
	desc := t.Description()
	var schema any
	if sp, ok := t.(SchemaProvider); ok {
		schema = sp.InputSchema()
	}
	var summary string
	if dt, ok := t.(DeferrableTool); ok {
		summary = strings.TrimSpace(dt.ServerSummary())
	}

	nameTokens := tokenizeSearchText(meta.Name)
	tokens := make([]string, 0, len(nameTokens)*2+16)
	// Weight canonical tool name segments 2x so exact tool/server matches rank first.
	tokens = append(tokens, nameTokens...)
	tokens = append(tokens, nameTokens...)
	if summary != "" {
		tokens = append(tokens, tokenizeSearchText(summary)...)
	}
	tokens = append(tokens, tokenizeSearchText(desc)...)
	for _, prop := range extractSchemaPropertyNames(schema) {
		tokens = append(tokens, tokenizeSearchText(prop)...)
	}

	tf := make(map[string]int, len(tokens))
	for _, tok := range tokens {
		tf[tok]++
	}
	return toolSearchDoc{
		name:          meta.Name,
		description:   desc,
		sideEffect:    meta.SideEffect,
		inputSchema:   schema,
		serverSummary: summary,
		tokens:        tokens,
		termFreq:      tf,
	}
}

func scoreBM25(docs []toolSearchDoc, query string) []struct {
	doc   toolSearchDoc
	score float64
} {
	rawTerms := tokenizeSearchText(query)
	if len(rawTerms) == 0 || len(docs) == 0 {
		return nil
	}
	seenQ := make(map[string]struct{}, len(rawTerms))
	terms := make([]string, 0, len(rawTerms))
	for _, tok := range rawTerms {
		if _, exists := seenQ[tok]; exists {
			continue
		}
		seenQ[tok] = struct{}{}
		terms = append(terms, tok)
	}

	df := make(map[string]int, len(terms))
	totalLen := 0
	for _, d := range docs {
		totalLen += len(d.tokens)
		for _, qt := range terms {
			if d.termFreq[qt] > 0 {
				df[qt]++
			}
		}
	}
	avgLen := float64(totalLen) / float64(len(docs))
	if avgLen == 0 {
		avgLen = 1
	}
	n := float64(len(docs))

	type scored struct {
		doc   toolSearchDoc
		score float64
	}
	results := make([]scored, 0, len(docs))
	for _, d := range docs {
		docLen := float64(len(d.tokens))
		score := 0.0
		for _, qt := range terms {
			tf := float64(d.termFreq[qt])
			if tf == 0 {
				continue
			}
			docFreq := float64(df[qt])
			idf := math.Log(1.0 + (n-docFreq+0.5)/(docFreq+0.5))
			denom := tf + bm25K1*(1.0-bm25B+bm25B*(docLen/avgLen))
			score += idf * (tf * (bm25K1 + 1.0)) / denom
		}
		if score > 0 {
			results = append(results, scored{doc: d, score: score})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].doc.name < results[j].doc.name
	})

	out := make([]struct {
		doc   toolSearchDoc
		score float64
	}, len(results))
	for i, r := range results {
		out[i].doc = r.doc
		out[i].score = r.score
	}
	return out
}

type toolSearchTool struct {
	registry *Registry
}

func newToolSearchTool(r *Registry) Tool {
	return &toolSearchTool{registry: r}
}

func (t *toolSearchTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            ToolSearchName,
		SideEffect:      false,
		UntrustedSource: false,
		ReadOnly:        true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *toolSearchTool) Description() string {
	return "Search deferred MCP tools by keyword to reveal their full parameter schemas for this task."
}

func (t *toolSearchTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{
				"type":        "string",
				"description": "Space-separated keywords matching tool name, server, description, or parameter names.",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum number of matching tools to reveal (default 3, range 1-10).",
			},
		},
		"required": []string{"query"},
	}
}

func (t *toolSearchTool) Execute(_ context.Context, _ *store.Bot, args map[string]any) (ToolOutput, error) {
	query, _ := args["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return ToolOutput{}, errors.New("tools.search: missing required 'query'")
	}
	limit := defaultToolSearchLimit
	switch v := args["limit"].(type) {
	case float64:
		limit = int(v)
	case int:
		limit = v
	case int64:
		limit = int(v)
	}
	if limit <= 0 {
		limit = defaultToolSearchLimit
	}
	if limit > maxToolSearchLimit {
		limit = maxToolSearchLimit
	}

	docs := t.registry.deferredSearchDocs()
	ranked := scoreBM25(docs, query)
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	matches := make([]map[string]any, 0, len(ranked))
	revealed := make([]string, 0, len(ranked))
	for _, item := range ranked {
		d := item.doc
		m := map[string]any{
			"name":        d.name,
			"description": truncateRunes(d.description, toolSearchDescRuneLimit),
			"side_effect": d.sideEffect,
		}
		if d.inputSchema != nil {
			m["input_schema"] = d.inputSchema
		}
		matches = append(matches, m)
		revealed = append(revealed, d.name)
	}

	return ToolOutput{
		Untrusted: false,
		Data: map[string]any{
			"query":    query,
			"matches":  matches,
			"revealed": revealed,
		},
	}, nil
}

// revealedToolsFromSteps reconstructs the set of deferred MCP tool names revealed
// via tools.search from persisted SQLite task_steps rows (crash-safe across restarts).
func revealedToolsFromSteps(steps []store.TaskStep) map[string]bool {
	var revealed map[string]bool
	for _, st := range steps {
		if st.Kind != store.StepToolResult {
			continue
		}
		var payload struct {
			Tool string `json:"tool"`
			Data struct {
				Revealed []string `json:"revealed"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(st.PayloadJSON), &payload); err != nil {
			continue
		}
		if payload.Tool != ToolSearchName || len(payload.Data.Revealed) == 0 {
			continue
		}
		if revealed == nil {
			revealed = make(map[string]bool, len(payload.Data.Revealed))
		}
		for _, name := range payload.Data.Revealed {
			if n := strings.TrimSpace(name); n != "" {
				revealed[n] = true
			}
		}
	}
	return revealed
}
