package policy

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestLLMAutoReviewerParsingAndFallback(t *testing.T) {
	ctx := context.Background()

	// Valid fenced JSON.
	r := &LLMAutoReviewer{
		Complete: func(_ context.Context, _, _ string) (string, error) {
			return "```json\n{\"verdict\":\"PASS\",\"note\":\"Looks safe and scoped.\"}\n```", nil
		},
	}
	res, err := r.Review(ctx, ReviewRequest{ProposedToolCall: "git.push"})
	if err != nil || res.Verdict != "PASS" || !strings.Contains(res.Note, "Looks safe") {
		t.Fatalf("expected PASS review, got %+v err=%v", res, err)
	}

	// Malformed JSON fails safe to WARN.
	rBad := &LLMAutoReviewer{
		Complete: func(_ context.Context, _, _ string) (string, error) { return "not json", nil },
	}
	res, _ = rBad.Review(ctx, ReviewRequest{ProposedToolCall: "git.push"})
	if res.Verdict != "WARN" {
		t.Fatalf("expected WARN on malformed JSON, got %+v", res)
	}

	// Invalid verdict string fails safe to WARN.
	rBadVerdict := &LLMAutoReviewer{
		Complete: func(_ context.Context, _, _ string) (string, error) { return `{"verdict":"ALLOW","note":"nope"}`, nil },
	}
	res, _ = rBadVerdict.Review(ctx, ReviewRequest{ProposedToolCall: "git.push"})
	if res.Verdict != "WARN" {
		t.Fatalf("expected WARN on invalid verdict, got %+v", res)
	}

	// Completion error fails safe to WARN.
	rErr := &LLMAutoReviewer{
		Complete: func(_ context.Context, _, _ string) (string, error) { return "", errors.New("timeout") },
	}
	res, _ = rErr.Review(ctx, ReviewRequest{ProposedToolCall: "git.push"})
	if res.Verdict != "WARN" {
		t.Fatalf("expected WARN on LLM error, got %+v", res)
	}
}

func TestDeterministicAutoReviewer(t *testing.T) {
	ctx := context.Background()
	rev := DeterministicAutoReviewer{}

	// BLOCK push to main.
	res, _ := rev.Review(ctx, ReviewRequest{
		ProposedToolCall: "git.push",
		Args:             map[string]any{"branch": "main"},
	})
	if res.Verdict != "BLOCK" {
		t.Fatalf("expected BLOCK on push to main, got %+v", res)
	}

	// WARN with diff stat included for git.push to agent/*.
	res, _ = rev.Review(ctx, ReviewRequest{
		ProposedToolCall: "git.push",
		Args:             map[string]any{"branch": "agent/fix"},
		DiffOrPayload:    "README.md | 2 +-\n1 file changed, 1 insertion(+)",
	})
	if res.Verdict != "WARN" || !strings.Contains(res.Note, "README.md") {
		t.Fatalf("expected WARN containing diff stat, got %+v", res)
	}

	// WARN on tainted task.
	res, _ = rev.Review(ctx, ReviewRequest{
		ProposedToolCall: "workspace.write",
		Tainted:          true,
	})
	if res.Verdict != "WARN" || !strings.Contains(strings.ToLower(res.Note), "tainted") {
		t.Fatalf("expected tainted WARN, got %+v", res)
	}

	// PASS on low-risk tool.
	res, _ = rev.Review(ctx, ReviewRequest{
		ProposedToolCall: "workspace.write",
		Tainted:          false,
	})
	if res.Verdict != "PASS" {
		t.Fatalf("expected PASS on untainted workspace.write, got %+v", res)
	}
}
