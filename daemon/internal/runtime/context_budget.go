package runtime

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultContextWindowTokens is a safe default budget for OpenAI-compatible endpoints.
	// Override via LLM_CONTEXT_WINDOW (e.g. 200000 or 1048576 depending on provider/model).
	DefaultContextWindowTokens = 128000
	defaultOutputReserveTokens = 4096
)

func contextWindowFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("LLM_CONTEXT_WINDOW"))
	if raw == "" {
		return DefaultContextWindowTokens
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 2048 {
		return DefaultContextWindowTokens
	}
	return n
}

// estimateTextTokens provides a lightweight, zero-dependency token estimate (~3.5 chars/token + overhead).
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	return (len(s)+3)/4 + 4
}

func estimateOpenAIMsgsTokens(msgs []openAIChatMsg) int {
	total := 0
	for _, m := range msgs {
		total += 4 + estimateTextTokens(m.Content)
		for _, tc := range m.ToolCalls {
			total += 8 + estimateTextTokens(tc.Function.Name) + estimateTextTokens(tc.Function.Arguments)
		}
	}
	return total
}

func estimateToolDefsTokens(toolsPayload []map[string]any) int {
	if len(toolsPayload) == 0 {
		return 0
	}
	b, err := json.Marshal(toolsPayload)
	if err != nil {
		return len(toolsPayload) * 64
	}
	return estimateTextTokens(string(b))
}

// parseUserTurnBoundaries returns indices where a new user turn begins so trimming
// never splits an assistant/tool sequence across a cut.
func parseUserTurnBoundaries(history []openAIChatMsg) []int {
	var boundaries []int
	for i, m := range history {
		if m.Role == "user" {
			boundaries = append(boundaries, i)
		}
	}
	return boundaries
}

// trimHistoryToContextBudget drops the oldest complete user turns from history so that
// systemPrompt + trimmedHistory + activeSteps + tools + outputReserve fits within contextWindow.
// The leading system prompt and activeSteps are always preserved intact.
func trimHistoryToContextBudget(
	systemPrompt *openAIChatMsg,
	history []openAIChatMsg,
	activeSteps []openAIChatMsg,
	toolsPayload []map[string]any,
	contextWindow int,
	outputReserve int,
) []openAIChatMsg {
	if contextWindow <= 0 {
		contextWindow = DefaultContextWindowTokens
	}
	if outputReserve <= 0 {
		outputReserve = defaultOutputReserveTokens
	}
	if outputReserve >= contextWindow/2 {
		outputReserve = contextWindow / 4
	}

	fixedTokens := estimateToolDefsTokens(toolsPayload) + estimateOpenAIMsgsTokens(activeSteps) + outputReserve
	if systemPrompt != nil {
		fixedTokens += 4 + estimateTextTokens(systemPrompt.Content)
	}

	kept := append([]openAIChatMsg(nil), history...)
	for len(kept) > 0 && fixedTokens+estimateOpenAIMsgsTokens(kept) > contextWindow {
		turns := parseUserTurnBoundaries(kept)
		if len(turns) >= 2 {
			// Drop the oldest complete user turn cleanly.
			kept = kept[turns[1]:]
		} else {
			// Single remaining turn still exceeds budget; drop history to protect activeSteps.
			kept = nil
		}
	}

	out := make([]openAIChatMsg, 0, 1+len(kept)+len(activeSteps))
	if systemPrompt != nil {
		out = append(out, *systemPrompt)
	}
	out = append(out, kept...)
	out = append(out, activeSteps...)
	return out
}
