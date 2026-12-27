package runtime

import (
	"strings"
	"testing"
)

func TestTrimHistoryToContextBudgetDropsOldestWholeTurns(t *testing.T) {
	sys := &openAIChatMsg{Role: "system", Content: "You are Locus."}
	big := strings.Repeat("a", 1600) // ~400 tokens
	history := []openAIChatMsg{
		{Role: "user", Content: "turn-1 " + big},
		{Role: "assistant", Content: "reply-1 " + big},
		{Role: "user", Content: "turn-2 " + big},
		{Role: "assistant", Content: "reply-2 " + big},
		{Role: "user", Content: "turn-3 recent question"},
	}
	activeSteps := []openAIChatMsg{
		{Role: "assistant", Content: "Proposed tool call (step 0)"},
		{Role: "user", Content: "Tool result (step 0): ok"},
	}

	// Budget tight enough to drop turn-1 and turn-2, but keep system + turn-3 + activeSteps.
	out := trimHistoryToContextBudget(sys, history, activeSteps, nil, 700, 100)

	if len(out) == 0 || out[0].Role != "system" {
		t.Fatalf("expected system prompt preserved at index 0, got %+v", out)
	}
	// Active steps must remain at the tail untouched.
	if out[len(out)-1].Content != "Tool result (step 0): ok" || out[len(out)-2].Content != "Proposed tool call (step 0)" {
		t.Fatalf("active steps were disturbed: %+v", out)
	}
	// Turn 3 must be retained while Turn 1 is dropped.
	joined := ""
	for _, m := range out {
		joined += m.Content + "\n"
	}
	if strings.Contains(joined, "turn-1") {
		t.Fatalf("expected oldest turn-1 to be trimmed, got %+v", out)
	}
	if !strings.Contains(joined, "turn-3 recent question") {
		t.Fatalf("expected recent turn-3 to be preserved, got %+v", out)
	}
}
